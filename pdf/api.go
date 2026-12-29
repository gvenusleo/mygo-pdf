package pdf

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// Fit controls the base scale before applying the user's zoom multiplier.
type Fit uint8

const (
	FitWidth Fit = iota
	FitPage
)

// LoadMode determines whether a load replaces the document or refreshes it in place.
type LoadMode uint8

const (
	OpenDocument LoadMode = iota
	RefreshDocument
)

// LoadOptions controls how a PDF is opened or refreshed.
type LoadOptions struct {
	Mode LoadMode
	// Password is the optional PDF password. Embedded NUL characters are invalid.
	Password string
}

// RenderState describes the currently visible portion of the displayed document.
type RenderState uint8

const (
	RenderEmpty RenderState = iota
	RenderPending
	RenderRefining
	RenderReady
	RenderFailed
)

// State is a snapshot of the viewer. Page is one-based, or zero when empty.
// It reports the explicitly selected page until the vertical scroll offset changes,
// then follows the viewport center. Zoom and its bounds are multipliers of the
// current fit scale.
type State struct {
	RequestGeneration   uint64
	DisplayedGeneration uint64
	Page, PageCount     int
	Zoom                float32
	MinZoom, MaxZoom    float32
	Fit                 Fit
	Rotation            int
	Find                FindState
	Edit                EditState
	HasSelection        bool
	Loading             bool
	Render              RenderState
	Err                 error
}

// Options customizes zoom, editing, platform integration and the built-in menu labels.
type Options struct {
	// MinZoom and MaxZoom bound the multiplier of the current fit scale.
	// Zero selects 0.5 for MinZoom or 4 for MaxZoom. The range must include 1
	// and stay between 2^-24 and 8.
	MinZoom, MaxZoom float32
	// LibraryPath optionally overrides the PDFium library with an absolute path.
	LibraryPath string
	// Editable enables in-memory document editing through [Viewer.Editor].
	// When false, read-only viewing skips edit state, annotation indexing, and
	// form-fill initialization.
	Editable bool
	// FontResolver optionally returns standalone TrueType (.ttf) font bytes for
	// inserted text and FreeText annotations (for example, CJK system or bundled fonts).
	// It runs on the viewer's background worker goroutine, so implementations must be
	// concurrency-safe. TrueType collections (.ttc) and CFF OpenType (.otf) files are
	// not supported by PDFium. Returning a non-nil error fails the text operation.
	// When nil, PDFium standard fonts are used.
	FontResolver func(family, sample string) ([]byte, error)
	// OnLink receives validated http, https and mailto URLs on the UI thread.
	OnLink func(string)
	// OnEditAnnotation is called on the UI thread when the user requests to create
	// or edit a text or note annotation interactively (via ToolTextBox, ToolNote,
	// double-clicking a text/note annotation, or pressing Enter while selected).
	// The host owns all text-entry UI (font, size, color, styling, commit/cancel).
	OnEditAnnotation func(EditRequest)
	// Overlay optionally builds host-owned UI mounted over the scrollable page
	// canvas (for example, an in-place text editor or anchored note popover).
	// Empty areas pass pointer events through to the PDF pages underneath; use
	// [Viewer.PageRectToOverlay] with absolute positioning to align elements to
	// page coordinates.
	Overlay func()
	// ContextMenu optionally replaces the viewer's built-in right-click menu.
	// When nil, the viewer displays its default read-only menu. Pass a no-op
	// function to suppress the right-click menu.
	ContextMenu func(m *ui.Menu)
	// OpenExternal adds a menu item that lets the host open the current file
	// in the default context menu (ignored when ContextMenu is set).
	OpenExternal func()
	// CanOpenExternal optionally decides whether the current document offers OpenExternal.
	CanOpenExternal func() bool
	Labels          Labels
}

// Labels contains optional overrides for English viewer labels.
type Labels struct {
	Document, Page, Copy, ZoomIn, ZoomOut, FitWidth, FitPage, OpenExternal string
}

// ChineseLabels returns Simplified Chinese viewer labels. Page is a format string.
func ChineseLabels() Labels {
	return Labels{
		Document: "PDF 页面", Page: "第 %d 页", Copy: "复制", ZoomIn: "放大", ZoomOut: "缩小",
		FitWidth: "适应宽度", FitPage: "适应页面", OpenExternal: "在默认应用中打开",
	}
}

// NewViewer binds a viewer to a window, including display changes and closure.
// It returns an error for an invalid zoom range. Call it and the viewer's
// public operations on the window's UI thread, except [Viewer.Done].
func NewViewer(win *mygo.Window, options Options) (*Viewer, error) {
	if err := options.resolveZoomRange(); err != nil {
		return nil, err
	}
	v := newViewer(win.Update, func() (*engine, error) { return resourceEngine(options.LibraryPath) })
	v.options = options
	if options.Editable {
		v.editor = newEditor(v)
	}
	v.invalidate = win.Invalidate
	v.unbind = win.OnClosed(v.Close)
	// Start with the primary display scale for pre-mount loads; once mounted,
	// mountViewport follows Context.Scale and Context.Zoom reactively.
	v.setScale(mygo.Screen.PrimaryDisplay().ScaleFactor)
	return v, nil
}

const (
	defaultMinZoom, defaultMaxZoom = 0.5, 4
	minAllowedZoom, maxAllowedZoom = 1.0 / (1 << 24), 8
)

func (o *Options) resolveZoomRange() error {
	o.MinZoom = cmp.Or(o.MinZoom, defaultMinZoom)
	o.MaxZoom = cmp.Or(o.MaxZoom, defaultMaxZoom)
	// Large multipliers make small scroll deltas disappear in MyGo's float32 offsets.
	if !(o.MinZoom >= minAllowedZoom && o.MinZoom <= 1 && o.MaxZoom >= 1 && o.MaxZoom <= maxAllowedZoom) {
		return fmt.Errorf("invalid zoom range [%g, %g]: expected bounds between 2^-24 and %d containing 1", o.MinZoom, o.MaxZoom, maxAllowedZoom)
	}
	return nil
}

// LoadBytes schedules a PDF. The caller hands over an immutable byte slice.
// Refreshing a previously measured document waits for the viewer's current layout.
// Zero means the request was already canceled or the viewer was closed.
func (v *Viewer) LoadBytes(ctx context.Context, data []byte, mode LoadMode) uint64 {
	return v.LoadBytesWithOptions(ctx, data, LoadOptions{Mode: mode})
}

// LoadBytesWithOptions schedules a PDF from immutable bytes, with an optional password.
// It takes ownership of data under the same contract as LoadBytes.
func (v *Viewer) LoadBytesWithOptions(ctx context.Context, data []byte, options LoadOptions) uint64 {
	return v.load(ctx, &loadJob{data: data, password: options.Password}, options.Mode)
}

// LoadReaderAt schedules a PDF from a local random-access source. The caller
// keeps the reader open and its contents stable until released closes, then
// closes it if needed. ReadAt should return promptly and avoid reentering the
// viewer. Canceling a completed load does not release its displayed source.
// The input size and page count limits also apply to this method.
// A rejected request returns zero and an already-closed channel.
func (v *Viewer) LoadReaderAt(ctx context.Context, reader io.ReaderAt, size int64, options LoadOptions) (generation uint64, released <-chan struct{}) {
	done := make(chan struct{})
	release := sync.OnceFunc(func() { close(done) })
	job := &loadJob{reader: reader, size: size, password: options.Password, release: release}
	return v.load(ctx, job, options.Mode), done
}

func (v *Viewer) load(ctx context.Context, job *loadJob, mode LoadMode) uint64 {
	if ctx == nil {
		ctx = context.Background()
	}
	if v.closed || ctx.Err() != nil {
		job.releaseSource()
		return 0
	}
	v.stopLoad()
	v.cancelOutlineRequest()
	v.clearFind()
	if mode != RefreshDocument {
		v.clearDocument()
	}
	ctx, v.cancelLoad = context.WithCancel(ctx)
	v.loadID++
	id, publish := v.loadID, v.publish
	v.loadErr = nil
	v.stopCancellation = context.AfterFunc(ctx, func() {
		publish(func() {
			if !v.closed && v.loadID == id && v.cancelLoad != nil {
				v.stopLoad()
				v.loadErr = ctx.Err()
				v.notify()
			}
		})
	})
	job.ctx, job.id, job.viewport = ctx, id, v.loadViewport()
	v.worker.submitLoad(job)
	v.redraw()
	return id
}

func (v *Viewer) stopLoad() {
	v.resolveRefresh(false)
	if v.cancelLoad != nil {
		v.stopCancellation()
		v.cancelLoad()
		v.worker.cancelQueuedLoad(v.loadID)
		v.cancelLoad, v.stopCancellation = nil, nil
	}
}

// State returns the current document, viewport, load and render status.
func (v *Viewer) State() State {
	var edit EditState
	if v.editor != nil {
		edit = v.editor.state()
	}
	s := State{RequestGeneration: v.loadID, DisplayedGeneration: v.document, PageCount: len(v.pages), Zoom: v.zoom, Fit: v.fit,
		MinZoom: v.minZoom(), MaxZoom: v.maxZoom(),
		Rotation: v.rotation, Find: v.findState, Edit: edit, HasSelection: v.hasSelection, Loading: v.cancelLoad != nil, Err: v.loadErr}
	if len(v.pages) == 0 {
		return s
	}
	if s.Err == nil {
		s.Err = v.interactionErr
	}
	s.Page = v.currentPage() + 1
	s.Render = RenderReady
	first, last := v.visiblePages()
	demand := pageRasterDemand{}
	deferred := v.zoomGesture.active()
	for i := first; i <= last; i++ {
		entry := v.cache[i]
		if s.Err == nil && len(v.metadata) > 0 {
			s.Err = v.metadata[i].err
		}
		var rasterErr error
		if entry.err != nil || v.dimensionErrors[i] != nil {
			if demand.budget == 0 {
				demand = v.pageRasterDemand(first, last)
			}
			rasterErr = v.pageRasterError(i, demand)
		}
		if rasterErr != nil {
			s.Render = RenderFailed
			if s.Err == nil {
				s.Err = rasterErr
			}
		} else if entry.frame == nil && s.Render != RenderFailed {
			s.Render = RenderPending
		}
	}
	if !deferred {
		for _, key := range v.tileKeys {
			if entry := v.tiles[key]; entry.err != nil {
				s.Render = RenderFailed
				if s.Err == nil {
					s.Err = entry.err
				}
			}
		}
	}
	if s.Render == RenderReady && (deferred || v.visibleWorkPending()) {
		s.Render = RenderRefining
	}
	return s
}

// OnChange subscribes to coalesced UI-thread state changes.
// Call the returned unsubscribe function on the window's UI thread.
func (v *Viewer) OnChange(fn func(State)) func() {
	if v.closed || fn == nil {
		return func() {}
	}
	v.nextSubscriber++
	id := v.nextSubscriber
	if v.subscribers == nil {
		v.subscribers = make(map[uint64]func(State))
		v.lastState = v.State()
	}
	v.subscribers[id] = fn
	return func() { delete(v.subscribers, id) }
}

func (v *Viewer) notify() {
	if len(v.subscribers) == 0 || v.notificationQueued || statesEqual(v.State(), v.lastState) {
		return
	}
	v.notificationQueued = true
	v.publish(func() {
		v.notificationQueued = false
		if v.closed || len(v.subscribers) == 0 {
			return
		}
		s := v.State()
		if statesEqual(s, v.lastState) {
			return
		}
		v.lastState = s
		for id := range v.subscribers {
			if v.closed || !statesEqual(v.State(), s) {
				break
			}
			v.subscribers[id](s)
		}
	})
}

// statesEqual compares two viewer snapshots without panicking when an error
// field holds an uncomparable host error type (for example, a struct with slices).
func statesEqual(a, b State) bool {
	if !errorsEqual(a.Err, b.Err) || !errorsEqual(a.Find.Err, b.Find.Err) || !errorsEqual(a.Edit.Err, b.Edit.Err) {
		return false
	}
	a.Err, b.Err = nil, nil
	a.Find.Err, b.Find.Err = nil, nil
	a.Edit.Err, b.Edit.Err = nil, nil
	return a == b
}

func errorsEqual(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return a.Error() == b.Error()
}

// CopySelection copies the current text selection to the system clipboard.
// It does nothing when no text is selected or the viewer is not mounted.
func (v *Viewer) CopySelection() {
	if v == nil || v.closed || !v.hasSelection || v.ctx == nil {
		return
	}
	v.copySelection(v.ctx)
}

// PageRectToOverlay maps a 1-based page's [PageRect] into the coordinate space
// of [Options.Overlay] (scroll-content DIPs) and returns the current DIP-per-point
// scale factor. Calling it inside a reactive MyGo attribute subscribes to layout
// changes (zoom, rotation, window resize, and page edits).
func (v *Viewer) PageRectToOverlay(page int, r PageRect) (rect ui.Rect, scale float32, ok bool) {
	if v == nil || v.closed {
		return ui.Rect{}, 0, false
	}
	v.ensureViewState()
	_ = v.layoutRev.Get()
	idx := page - 1
	if v.document == 0 || idx < 0 || idx >= len(v.pages) {
		return ui.Rect{}, 0, false
	}
	pb := v.layout.page(idx)
	if pb.W <= 0 || pb.H <= 0 {
		return ui.Rect{}, 0, false
	}
	vr := v.pageToViewRect(idx, r, pb)
	sz := v.layout.Geometry.Size(idx)
	sc := float32(1)
	if sz.Width > 0 && sz.Height > 0 {
		if v.rotation&1 == 0 {
			sc = pb.W / sz.Width
		} else {
			sc = pb.W / sz.Height
		}
	}
	return vr, sc, true
}

// GoToPage selects a one-based page and scrolls toward its top as far as the layout permits.
// An unmeasured target is selected after its dimensions are available.
// It returns false for an invalid page. Deferred navigation errors appear in State.Err.
func (v *Viewer) GoToPage(page int) bool {
	if page < 1 || page > len(v.pages) {
		return false
	}
	v.navigateToWhenSized(page-1, func() {
		y := float32(0)
		if page > 1 {
			y = v.layout.page(page - 1).Y
		}
		v.navigateTo(page, y)
	})
	return true
}

// SetZoom sets the multiplier relative to the current fit mode, anchored at the
// viewport center and clamped to the viewer's zoom range.
func (v *Viewer) SetZoom(zoom float32) {
	if math.IsNaN(float64(zoom)) || len(v.pages) == 0 {
		return
	}
	v.zoomCentered(zoom)
	v.redraw()
}

// SetFit changes the fit mode and restores its base scale.
func (v *Viewer) SetFit(fit Fit) {
	if v.closed || fit > FitPage || v.fit == fit && v.zoom == 1 && !v.zoomGesture.active() {
		return
	}
	v.stopZoomGesture()
	anchor := v.anchor()
	v.fit, v.zoom = fit, 1
	v.layout = fitLayout(v.layout.Geometry, v.viewport())
	v.setScroll(min(v.scrollX, max(0, v.layout.Width-v.width)), min(v.layout.Offset(anchor), max(0, v.layout.Height-v.height)))
	v.redraw()
}

func (v *Viewer) syncView() {
	if v.hasDocument != nil {
		v.hasDocument.Set(len(v.pages) > 0)
	}
	if v.contentW != nil {
		v.contentW.Set(v.layout.Width)
	}
	if v.contentH != nil {
		v.contentH.Set(v.layout.Height)
	}
	if v.mounted && !v.placing && v.contentEl.Valid() {
		v.contentEl.Relayout()
	}
}

func (v *Viewer) redraw() {
	v.syncView()
	if !v.placing && v.invalidate != nil {
		v.invalidate()
	}
	v.notify()
}

func (v *Viewer) currentPage() int {
	if page := v.selectedPage(); page > 0 {
		return page - 1
	}
	y := v.scrollY + v.height/2
	page := v.layout.FirstPage(y)
	if page > 0 && float64(y) < v.layout.Top(page) {
		if float64(y)-v.layout.Bottom(page-1) <= v.layout.Top(page)-float64(y) {
			page--
		}
	}
	return page
}

func (v *Viewer) visibleWorkPending() bool {
	first, last := v.visiblePages()
	return slices.ContainsFunc(v.wanted, func(key rasterKey) bool {
		return key.Page >= first && key.Page <= last && v.cache[key.Page].failed != key && v.tiles[key].failed != key
	})
}
