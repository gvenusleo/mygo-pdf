package pdf

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"io"
	"slices"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/layout"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

const maxCachedAnnotPages = 64

type pendingImageSpec struct {
	img     image.Image
	rawData []byte
	bitmap  *ui.Bitmap
	width   int
	height  int
}

// Editor manages in-memory PDF editing bound to one [Viewer] on the window's UI thread.
type Editor struct {
	v                *Viewer
	document         uint64
	canModify        bool
	canAssemble      bool
	canAnnotate      bool
	canFillForms     bool
	tool             Tool
	style            ToolStyle
	customColor      bool
	selected         AnnotationID
	selectedPage     int // 0-based, or -1 when unknown/none
	revision         uint64
	nextReq          uint64
	err              error
	histSnap         historySnapshot
	annots           map[int][]Annotation
	annotReq         map[int]uint64
	annotOrder       []int
	formFields       map[int][]FormField
	formReq          map[int]uint64
	annotWanted      []geometryKey
	pendingTargetRev map[int]uint64
	formFocusedPage  int
	formTextFocused  bool
	formPointerDown  bool
	formFocusGen     uint64
	overlayRev       uint64
	drag             editDragState
	pendingOverlays  []pendingOverlay
	dragBase         dragBaseFrame
	cropBox          pendingCropBox
	pendingImage     *pendingImageSpec
	hiddenAnnot      AnnotationID
	copiedAnnot      *Annotation

	// Owned exclusively by the worker goroutine; never touched on the UI thread.
	workerHistory    editHistory
	workerHistoryDoc uint64
	formStashPage    int
	formStashID      uint64
	formStashDirty   bool
}

func newEditor(v *Viewer) *Editor {
	return &Editor{
		v:                v,
		style:            DefaultToolStyle(),
		selectedPage:     -1,
		annots:           make(map[int][]Annotation),
		annotReq:         make(map[int]uint64),
		formFields:       make(map[int][]FormField),
		formReq:          make(map[int]uint64),
		pendingTargetRev: make(map[int]uint64),
		formFocusedPage:  -1,
		workerHistory:    newEditHistory(maxUndoHistory),
		formStashPage:    -1,
	}
}

func (e *Editor) resetForDocument(doc uint64, canModify, canAssemble, canAnnotate, canFillForms bool) {
	e.clearTransientState(false)
	e.document = doc
	e.canModify = canModify
	e.canAssemble = canAssemble
	e.canAnnotate = canAnnotate
	e.canFillForms = canFillForms
	e.selected = ""
	e.selectedPage = -1
	e.hiddenAnnot = ""
	e.err = nil
	e.histSnap = historySnapshot{}
	e.copiedAnnot = nil
	e.pendingImage = nil
	if e.tool == ToolImage {
		e.tool = ToolSelect
	}
	e.resetFormFocusUI()
	clear(e.annots)
	clear(e.annotReq)
	e.annotOrder = nil
	clear(e.formFields)
	clear(e.formReq)
	e.annotWanted = nil
	clear(e.pendingTargetRev)
	e.overlayRev++
}

func (e *Editor) resetWorkerHistory() {
	e.workerHistory.reset()
	e.workerHistoryDoc = 0
	e.formStashPage = -1
	e.formStashID = 0
	e.formStashDirty = false
}

func (e *Editor) resetFormFocusUI() {
	e.formFocusedPage = -1
	e.formTextFocused = false
	e.formPointerDown = false
	e.formFocusGen++
}

func (e *Editor) clearTransientState(keepOverlay bool) {
	e.drag = editDragState{}
	e.cropBox = pendingCropBox{}
	if !keepOverlay {
		e.pendingOverlays = nil
		if e.hiddenAnnot == "" {
			e.dragBase = dragBaseFrame{}
		}
	}
}

func (e *Editor) ensureWorkerHistory(docID uint64) {
	if e.workerHistoryDoc != docID {
		e.workerHistory.reset()
		e.workerHistoryDoc = docID
		e.formStashPage = -1
		e.formStashID = 0
		e.formStashDirty = false
	}
}

func (e *Editor) state() EditState {
	selPage := 0
	if e.selected != "" {
		if e.selectedPage >= 0 {
			selPage = e.selectedPage + 1
		} else if p := e.findCachedAnnotPage(e.selected); p >= 0 {
			e.selectedPage = p
			selPage = p + 1
		}
	}
	return EditState{
		Enabled:         true,
		Revision:        e.revision,
		Dirty:           e.histSnap.dirty,
		CanUndo:         e.histSnap.canUndo,
		CanRedo:         e.histSnap.canRedo,
		CanModify:       e.canModify,
		CanAssemble:     e.canAssemble,
		CanAnnotate:     e.canAnnotate,
		CanFillForms:    e.canFillForms,
		Dragging:        e.drag.active,
		Tool:            e.tool,
		Selected:        e.selected,
		SelectedPage:    selPage,
		HasPendingCrop:  e.cropBox.active,
		HasPendingImage: e.pendingImage != nil,
		Err:             e.err,
	}
}

// SelectedAnnotation returns a copy of the currently selected annotation from
// the viewer's UI-thread cache (including newly created pending annotations),
// or false when nothing is selected.
func (e *Editor) SelectedAnnotation() (Annotation, bool) {
	if e == nil || e.v.closed || e.selected == "" {
		return Annotation{}, false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok {
		if e.selectedPage >= 0 {
			if ov, found := e.findPendingOverlay(e.selectedPage, e.selected); found {
				a, ok = ov.annot, true
			}
		}
		if !ok {
			return Annotation{}, false
		}
	}
	a.Quads = slices.Clone(a.Quads)
	a.Strokes = cloneStrokes(a.Strokes)
	return a, true
}

// SetHiddenAnnotation temporarily hides one annotation from the underlying page
// raster while the host edits it in place (for example, with a transparent
// overlay input). Pass an empty ID to restore normal rendering.
func (e *Editor) SetHiddenAnnotation(id AnnotationID) {
	if e == nil || e.v.closed || e.hiddenAnnot == id {
		return
	}
	prev := e.hiddenAnnot
	prevPage := e.findAnnotPage(prev)
	if prevPage < 0 && e.dragBase.annotID == prev && e.dragBase.reqID != 0 {
		prevPage = e.dragBase.page
	}
	e.hiddenAnnot = id
	if id == "" {
		if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
			e.dragBase = dragBaseFrame{}
		}
		e.overlayRev++
		if prevPage >= 0 {
			e.v.repaintPageOverlay(prevPage)
		} else {
			e.v.redraw()
		}
		return
	}
	if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
	}
	newPage := e.findAnnotPage(id)
	if newPage >= 0 {
		e.requestDragBase(newPage, id, false)
	}
	e.overlayRev++
	if prevPage >= 0 && prevPage != newPage {
		e.v.repaintPageOverlay(prevPage)
	}
	if newPage >= 0 {
		e.v.repaintPageOverlay(newPage)
	} else if prevPage < 0 {
		e.v.redraw()
	}
}

func (e *Editor) findAnnotPage(id AnnotationID) int {
	if id == "" {
		return -1
	}
	if p := e.findCachedAnnotPage(id); p >= 0 {
		return p
	}
	for _, ov := range e.pendingOverlays {
		if ov.annotID == id {
			return ov.page
		}
	}
	return -1
}

func (e *Editor) refreshHiddenDragBase() {
	if e.hiddenAnnot == "" {
		return
	}
	if page := e.findAnnotPage(e.hiddenAnnot); page >= 0 {
		e.requestDragBase(page, e.hiddenAnnot, false)
	} else {
		e.hiddenAnnot = ""
		if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
			e.dragBase = dragBaseFrame{}
		}
	}
}

// EditingText reports whether an interactive AcroForm text field currently owns
// keyboard input.
func (e *Editor) EditingText() bool {
	if e == nil || e.v.closed {
		return false
	}
	return e.formTextFocused
}

func (e *Editor) checkReady() error {
	if e == nil || e.v == nil || e.v.closed || e.v.document == 0 || len(e.v.pages) == 0 {
		return ErrNotEditable
	}
	return nil
}

func (e *Editor) beginMutation(ctx context.Context) error {
	if err := e.checkReady(); err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (e *Editor) checkPage(page int) (int, error) {
	if err := e.checkReady(); err != nil {
		return -1, err
	}
	idx := page - 1
	if idx < 0 || idx >= len(e.v.pages) {
		return -1, fmt.Errorf("%w: %d", ErrInvalidPage, page)
	}
	return idx, nil
}

func (e *Editor) nextAnnotID() AnnotationID {
	// Use a random 128-bit base32 token so IDs never collide across save/reload sessions.
	return AnnotationID("mygo-" + rand.Text()[:16])
}

// linkContext returns a context canceled when either ctx or the active document
// context (including Viewer.Close) is canceled, plus the non-nil caller context.
func (e *Editor) linkContext(ctx context.Context) (orig, linked context.Context, cleanup func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	docCtx := e.v.docContext
	if docCtx == nil || ctx == docCtx {
		return ctx, ctx, func() {}
	}
	l, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(docCtx, cancel)
	return ctx, l, func() {
		stop()
		cancel()
	}
}

func (e *Editor) setSelected(id AnnotationID, page int) {
	e.selected = id
	if id == "" {
		e.selectedPage = -1
		return
	}
	if page >= 0 {
		e.selectedPage = page
		return
	}
	e.selectedPage = e.findCachedAnnotPage(id)
}

func (e *Editor) bumpPendingTargetRev(page int) uint64 {
	next := max(e.v.pageRevision(page), e.pendingTargetRev[page]) + 1
	e.pendingTargetRev[page] = next
	return next
}

// SetTool selects the active interactive editing tool.
func (e *Editor) SetTool(tool Tool) {
	if e == nil || e.v.closed || tool > ToolCrop {
		return
	}
	if tool != ToolSelect {
		e.blurFormFocus()
		e.setSelected("", -1)
	}
	if tool != ToolImage {
		e.pendingImage = nil
	}
	e.v.pointer = pointerDrag{}
	if e.tool == tool && !e.drag.active && (tool != ToolCrop || e.cropBox.active) {
		return
	}
	e.tool = tool
	e.clearTransientState(false)
	if tool == ToolCrop && len(e.v.pages) > 0 {
		p := e.v.currentPage()
		if p >= 0 && p < len(e.v.pages) {
			sz := e.v.layout.Geometry.Size(p)
			if sz.Width > 48 && sz.Height > 48 {
				mx := min(float32(36), sz.Width*0.08)
				my := min(float32(36), sz.Height*0.08)
				e.cropBox = pendingCropBox{
					active: true,
					page:   p,
					rect:   PageRect{X: mx, Y: my, W: sz.Width - 2*mx, H: sz.Height - 2*my},
				}
			}
		}
	}
	e.overlayRev++
	e.v.redraw()
}

// SetPendingImage stages an image (or PNG/JPEG bytes, such as a handwritten
// signature) for interactive placement and switches to [ToolImage]. Clicking or
// dragging on any page places an editable [AnnotationImage].
func (e *Editor) SetPendingImage(spec ImageInsertSpec) error {
	if err := e.checkReady(); err != nil {
		return err
	}
	img := spec.Image
	raw := bytes.Clone(spec.Data)
	if img == nil {
		if len(raw) == 0 {
			return fmt.Errorf("image or encoded image data is required")
		}
		decoded, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("decode image: %w", err)
		}
		img = decoded
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("image has empty bounds")
	}
	var rawJPEG []byte
	if len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff {
		rawJPEG = raw
	}
	e.pendingImage = &pendingImageSpec{
		img:     img,
		rawData: rawJPEG,
		bitmap:  ui.NewBitmap(img),
		width:   w,
		height:  h,
	}
	e.SetTool(ToolImage)
	return nil
}

// ApplyCrop commits the active interactive crop box staged in [ToolCrop].
// Returns [ErrNotFound] when no crop box is staged.
func (e *Editor) ApplyCrop(ctx context.Context) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if !e.cropBox.active {
		return ErrNotFound
	}
	page, r := e.cropBox.page, e.cropBox.rect
	e.cropBox = pendingCropBox{}
	e.overlayRev++
	err := e.CropPage(ctx, page+1, r)
	e.v.redraw()
	return err
}

// SetToolStyle updates the style applied to newly created annotations.
// A zero Color (A == 0) restores each tool's built-in default color.
// Explicit colors (A > 0) are applied verbatim without modifying their alpha channel.
func (e *Editor) SetToolStyle(style ToolStyle) {
	if e == nil || e.v.closed {
		return
	}
	e.style = style
	e.customColor = style.Color.A > 0
}

func (e *Editor) effectiveColor(tool Tool) RGBA {
	if e.customColor && e.style.Color.A > 0 {
		return e.style.Color
	}
	switch tool {
	case ToolHighlight:
		return RGBA{R: 255, G: 214, B: 10, A: 128}
	case ToolUnderline:
		return RGBA{R: 37, G: 99, B: 235, A: 255}
	case ToolStrikeout:
		return RGBA{R: 220, G: 38, B: 38, A: 255}
	case ToolNote:
		return RGBA{R: 255, G: 204, B: 0, A: 255}
	case ToolInk, ToolArrow, ToolLine:
		return RGBA{R: 220, G: 38, B: 38, A: 255}
	case ToolRect, ToolCircle:
		return RGBA{R: 37, G: 99, B: 235, A: 255}
	default:
		return RGBA{R: 37, G: 99, B: 235, A: 255}
	}
}

// ToolStyle returns the current default annotation style.
func (e *Editor) ToolStyle() ToolStyle {
	if e == nil {
		return DefaultToolStyle()
	}
	return e.style
}

// SelectAnnotation selects an existing annotation by ID, or clears selection when empty.
func (e *Editor) SelectAnnotation(id AnnotationID) {
	if e == nil || e.v.closed || e.selected == id {
		return
	}
	e.setSelected(id, -1)
	e.overlayRev++
	e.v.redraw()
}

// MarkSaved records the revision serialized by saveID (the request ID returned
// by [Editor.Save]) as clean. Pass 0 to mark the current revision as clean.
// If new edits occurred after saveID serialized, [EditState.Dirty] remains true.
func (e *Editor) MarkSaved(saveID uint64) {
	if e == nil || e.v.closed || e.v.document == 0 {
		return
	}
	if saveID == 0 {
		e.histSnap.dirty = false
	}
	docID := e.v.document
	docCtx := e.v.docContext
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			if saveID == 0 {
				e.flushPendingFormHistory(context.Background(), eng, doc)
			}
			e.workerHistory.markSaved(saveID)
			snap := e.workerHistory.snapshot()
			if e.formStashDirty {
				snap.dirty, snap.canUndo = true, true
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				e.histSnap = snap
				e.v.notify()
				return true
			})
		},
	})
	e.v.notify()
}

// Undo reverts the most recent edit step in strict FIFO order on the worker.
func (e *Editor) Undo(ctx context.Context) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	_, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return linked.Err()
	}
	docID, docCtx := e.v.document, e.v.docContext
	onceCleanup := sync.OnceFunc(cleanup)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: onceCleanup,
		run: func(eng *engine, doc *document) {
			defer onceCleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			op, ok := e.workerHistory.peekUndo()
			if !ok {
				return
			}
			outcome, err := op.undo(linked, eng, doc)
			if err == nil {
				e.workerHistory.commitUndo()
				outcome.clearOverlay = true
			}
			e.publishResult(docCtx, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
	return nil
}

// Redo re-applies the most recently undone edit step in strict FIFO order on the worker.
func (e *Editor) Redo(ctx context.Context) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	_, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return linked.Err()
	}
	docID, docCtx := e.v.document, e.v.docContext
	onceCleanup := sync.OnceFunc(cleanup)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: onceCleanup,
		run: func(eng *engine, doc *document) {
			defer onceCleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			op, ok := e.workerHistory.peekRedo()
			if !ok {
				return
			}
			outcome, err := op.redo(linked, eng, doc)
			if err == nil {
				e.workerHistory.commitRedo()
				outcome.clearOverlay = true
			}
			e.publishResult(docCtx, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
	return nil
}

// Save serializes the current in-memory PDF to w without modifying the original source.
// It executes in FIFO order after any queued edits and always invokes onDone on the
// UI thread once a non-zero request ID is returned (including with an error on
// cancellation, document switch, or viewer closure). Pass the returned request ID
// to [Editor.MarkSaved] after persisting the bytes.
func (e *Editor) Save(ctx context.Context, w io.Writer, opts SaveOptions, onDone func(error)) uint64 {
	if err := e.beginMutation(ctx); err != nil || w == nil {
		return 0
	}
	return e.submitSaveOp(ctx, func(callCtx context.Context, eng *engine, doc *document, reqID uint64) error {
		err := eng.Save(callCtx, doc, w, pdfium.SaveOptions{
			Incremental: opts.Incremental,
			Version:     opts.Version,
		})
		if err == nil {
			e.workerHistory.recordSave(reqID)
		}
		return err
	}, onDone)
}

func (e *Editor) submitSaveOp(ctx context.Context, fn func(context.Context, *engine, *document, uint64) error, onDone func(error)) uint64 {
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return 0
	}
	e.resetFormFocusUI()
	e.nextReq++
	reqID, docID := e.nextReq, e.v.document
	var doneOnce sync.Once
	finish := func(err error) {
		doneOnce.Do(func() {
			cleanup()
			if onDone == nil {
				return
			}
			e.v.publish(func() {
				if e.v.document == docID && !e.v.closed {
					e.err = err
					e.v.notify()
				}
				onDone(err)
			})
		})
	}
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: func() {
			err := orig.Err()
			if err == nil {
				err = ErrNotEditable
			}
			finish(err)
		},
		run: func(eng *engine, doc *document) {
			if err := linked.Err(); err != nil {
				if origErr := orig.Err(); origErr != nil {
					finish(origErr)
				} else {
					finish(ErrNotEditable)
				}
				return
			}
			if doc == nil || doc.ID != docID {
				finish(ErrNotEditable)
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			err := fn(linked, eng, doc, reqID)
			finish(err)
		},
	})
	return reqID
}

func (e *Editor) submitMutation(ctx context.Context, docID uint64, fn func(context.Context, *engine, *document) (editOutcome, historyOp, error)) {
	_, linked, cleanup := e.linkContext(ctx)
	docCtx := e.v.docContext
	onceCleanup := sync.OnceFunc(cleanup)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: onceCleanup,
		run: func(eng *engine, doc *document) {
			defer onceCleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			outcome, op, err := fn(linked, eng, doc)
			if err == nil && !outcome.noOp {
				dropped := e.workerHistory.push(op)
				eng.DropStashedPages(doc, dropped)
			}
			// Always deliver committed state through docCtx (not caller ctx) so UI
			// and worker cannot desync if caller ctx expires after mutation succeeds.
			e.publishResult(docCtx, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
}

func (e *Editor) publishResult(docCtx context.Context, docID uint64, outcome editOutcome, snap historySnapshot, err error) {
	e.v.deliver(docCtx, func() bool {
		if e.v.document != docID {
			return false
		}
		e.err = err
		e.histSnap = snap
		if err != nil {
			// Clear optimistic overlays and re-index dirty pages so failed optimistic moves revert.
			e.pendingOverlays = nil
			clear(e.pendingTargetRev)
			if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
				e.dragBase = dragBaseFrame{}
			}
			if e.selectedPage >= 0 {
				delete(e.annotReq, e.selectedPage)
			}
			e.v.redraw()
			return true
		}
		if outcome.noOp {
			if outcome.noOpAnnot != "" {
				e.removePendingOverlay(outcome.noOpPage, outcome.noOpAnnot)
				for page, list := range outcome.annots {
					e.storeAnnotCache(page, list)
				}
				if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
					e.dragBase = dragBaseFrame{}
				}
				e.overlayRev++
				e.v.repaintPageOverlay(outcome.noOpPage)
			}
			e.v.notify()
			return true
		}
		e.revision++
		e.applyOutcome(outcome)
		return true
	})
}

func (e *Editor) applyOutcome(outcome editOutcome) {
	e.resetFormFocusUI()
	if outcome.pages != nil {
		e.hiddenAnnot = ""
		e.clearTransientState(false)
		clear(e.annots)
		clear(e.annotReq)
		e.annotOrder = nil
		clear(e.formFields)
		clear(e.formReq)
		e.annotWanted = nil
		clear(e.pendingTargetRev)
		if outcome.selected != nil {
			e.setSelected(*outcome.selected, -1)
		} else {
			e.setSelected("", -1)
		}
		e.overlayRev++
		e.v.applyStructuralEdit(outcome.pages, outcome.oldToNew, outcome.dirtyPages)
		return
	}
	if outcome.clearOverlay {
		e.pendingOverlays = nil
		clear(e.pendingTargetRev)
		e.dragBase = dragBaseFrame{}
		if e.drag.active {
			e.drag = editDragState{}
		}
	}
	if len(outcome.dirtyPages) > 0 {
		e.v.invalidatePagesWithText(outcome.dirtyPages, outcome.invalidateText)
	}
	for page, list := range outcome.annots {
		e.storeAnnotCache(page, list)
		rev := e.v.pageRevision(page)
		e.annotReq[page] = rev
		// Keep formReq in sync when an annotation-only edit ran so we don't re-scan forms.
		if outcome.formFields == nil {
			if _, hadForm := e.formReq[page]; hadForm {
				e.formReq[page] = rev
			}
		}
	}
	if e.hiddenAnnot != "" {
		hp := e.findAnnotPage(e.hiddenAnnot)
		if hp < 0 {
			e.hiddenAnnot = ""
			if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
				e.dragBase = dragBaseFrame{}
			}
		} else if outcome.clearOverlay || slices.Contains(outcome.dirtyPages, hp) {
			e.requestDragBase(hp, e.hiddenAnnot, false)
		}
	}
	for page, fields := range outcome.formFields {
		e.formFields[page] = fields
		rev := e.v.pageRevision(page)
		e.formReq[page] = rev
		if outcome.annots == nil {
			if _, hadAnnot := e.annotReq[page]; hadAnnot {
				e.annotReq[page] = rev
			}
		}
	}
	if outcome.selected != nil {
		e.setSelected(*outcome.selected, -1)
	}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) storeAnnotCache(page int, list []Annotation) {
	e.annots[page] = list
	e.annotOrder = slices.DeleteFunc(e.annotOrder, func(p int) bool { return p == page })
	e.annotOrder = append(e.annotOrder, page)
	e.trimAnnotCaches()
}

func (e *Editor) trimAnnotCaches() {
	if len(e.annotOrder) <= maxCachedAnnotPages {
		return
	}
	first, last := e.v.visiblePages()
	for len(e.annotOrder) > maxCachedAnnotPages {
		evictIdx := slices.IndexFunc(e.annotOrder, func(p int) bool {
			return (p < first || p > last) && p != e.selectedPage && p != e.formFocusedPage
		})
		if evictIdx < 0 {
			return
		}
		p := e.annotOrder[evictIdx]
		e.annotOrder = slices.Delete(e.annotOrder, evictIdx, evictIdx+1)
		delete(e.annots, p)
		delete(e.annotReq, p)
		delete(e.formFields, p)
		delete(e.formReq, p)
	}
}

// applyStructuralEdit updates viewer layout and remaps untouched page caches
// when pages are inserted, deleted, reordered, rotated, or resized. It preserves
// incremental geometry for reader-backed documents with unmeasured pages.
func (v *Viewer) applyStructuralEdit(newPages []pageSize, oldToNew []int, dirtyPages []int) {
	// Cancel stale pending navigation, find, outline, and link focus before shrinking pages.
	v.pendingNavigation = nil
	v.clearFind()
	v.cancelOutlineRequest()
	v.focusedLink = semanticLinkKey{}

	anchor := v.centerAnchor()
	merged := mergePageSizes(v.layout.Geometry, newPages, oldToNew)
	if oldToNew != nil {
		v.remapCaches(len(merged), oldToNew)
		if anchor.Page >= 0 && anchor.Page < len(oldToNew) {
			if mapped := oldToNew[anchor.Page]; mapped >= 0 {
				anchor.Page = mapped
			} else {
				anchor.Page = min(anchor.Page, len(merged)-1)
				anchor.Fraction = 0
			}
		}
	}
	v.pages = merged
	if len(v.pageRev) != len(merged) {
		grown := make([]uint64, len(merged))
		copy(grown, v.pageRev)
		v.pageRev = grown
	}
	for _, p := range dirtyPages {
		if p >= 0 && p < len(v.pageRev) {
			v.pageRev[p]++
			delete(v.tilePreviews, p)
			v.evictPageErrors(p, true)
			// When page geometry changed in place (Rotate/Crop/ResetCrop), drop the
			// old-aspect whole-page bitmap so it never stretches into the new bounds.
			if oldToNew == nil {
				v.removePage(p)
				delete(v.dimensionErrors, p)
			}
		}
	}
	g := buildGeometryFromSizes(merged)
	v.layout = fitLayout(g, v.viewport())
	if v.docContext != nil {
		v.worker.startDimensions(loadPlan{layout: v.layout, keys: []rasterKey{{Document: v.document}}}, v.docContext)
	}
	v.restoreCenter(anchor)
	v.navigation = pageNavigation{}
	v.hasSelection, v.pointer = false, pointerDrag{}
	v.clearTiles()
	v.setRasterDemand(nil, -1, 0, nil)
	v.redraw()
}

func mergePageSizes(oldGeom layout.Geometry, newPages []pageSize, oldToNew []int) []pageSize {
	merged := slices.Clone(newPages)
	if oldToNew != nil {
		for oldIdx, newIdx := range oldToNew {
			if newIdx >= 0 && newIdx < len(merged) && merged[newIdx].Width <= 0 &&
				oldIdx < oldGeom.Count() && oldGeom.Exact(oldIdx) {
				merged[newIdx] = oldGeom.Size(oldIdx)
			}
		}
		return merged
	}
	for i := range merged {
		if merged[i].Width <= 0 && i < oldGeom.Count() && oldGeom.Exact(i) {
			merged[i] = oldGeom.Size(i)
		}
	}
	return merged
}

func buildGeometryFromSizes(sizes []pageSize) layout.Geometry {
	hasUnmeasured := false
	estimate := pageSize{Width: 595.28, Height: 841.89}
	for _, sz := range sizes {
		if sz.Width <= 0 || sz.Height <= 0 {
			hasUnmeasured = true
		} else if estimate.Width == 595.28 && estimate.Height == 841.89 {
			estimate = sz
		}
	}
	if !hasUnmeasured {
		return layout.NewGeometry(sizes)
	}
	g := layout.NewIncrementalGeometry(len(sizes), estimate)
	for i, sz := range sizes {
		if sz.Width > 0 && sz.Height > 0 {
			g.SetSize(i, sz)
		}
	}
	return g
}

func (v *Viewer) remapCaches(newCount int, oldToNew []int) {
	newRev := make([]uint64, newCount)
	newCache := make(map[int]cachedPage, len(v.cache))
	var newCacheSize int
	v.recency.Init()

	for oldIdx, newIdx := range oldToNew {
		if newIdx < 0 || newIdx >= newCount {
			continue
		}
		newRev[newIdx] = v.pageRevision(oldIdx)
		if entry, ok := v.cache[oldIdx]; ok && entry.frame != nil {
			entry.frame.key.Page = newIdx
			entry.recency = v.recency.PushFront(newIdx)
			newCache[newIdx] = entry
			newCacheSize += entry.frame.frameBytes()
		}
	}
	v.pageRev = newRev
	v.cache, v.cacheSize = newCache, newCacheSize
	// Drop cached link/text metadata on structural shifts so internal GoTo links re-resolve cleanly.
	v.resetMetadata()
	v.dimensionErrors = nil
}

// ensureVisibleAnnotations submits lazy, replaceable, lower-priority indexing
// requests for visible pages so fast scrolling on large PDFs never blocks rendering.
func (e *Editor) ensureVisibleAnnotations(first, last int) {
	if e.v.document == 0 || len(e.v.pages) == 0 || e.v.docContext == nil {
		return
	}
	var wanted []geometryKey
	for page := first; page <= last; page++ {
		rev := e.v.pageRevision(page)
		annotRev, hasAnnot := e.annotReq[page]
		formRev, hasForm := e.formReq[page]
		if !hasAnnot || annotRev != rev || !hasForm || formRev != rev {
			wanted = append(wanted, geometryKey{document: e.v.document, page: page, revision: rev})
		}
	}
	if !slices.Equal(wanted, e.annotWanted) {
		e.annotWanted = wanted
		e.v.worker.submitAnnotIndex(wanted)
	}
}

func (v *Viewer) readAnnotIndex(e *engine, doc *document, key geometryKey, ctx context.Context) {
	delivered := false
	if doc != nil && doc.ID == key.document && ctx.Err() == nil && v.editor != nil {
		rawAnnots, aErr := e.ListAnnotations(ctx, doc, key.page)
		rawForms, fErr := e.ListFormFields(ctx, doc, key.page)
		if ctx.Err() == nil && (aErr == nil || fErr == nil) {
			var annots []Annotation
			if aErr == nil {
				annots = convertAnnotations(rawAnnots)
			}
			var forms []FormField
			if fErr == nil {
				forms = convertFormFields(rawForms)
			}
			delivered = v.deliver(ctx, func() bool {
				if v.document != key.document || v.pageRevision(key.page) != key.revision || v.editor == nil {
					return false
				}
				ed := v.editor
				if aErr == nil {
					ed.storeAnnotCache(key.page, annots)
					ed.annotReq[key.page] = key.revision
				}
				if fErr == nil {
					ed.formFields[key.page] = forms
					ed.formReq[key.page] = key.revision
				}
				ed.annotWanted = slices.DeleteFunc(ed.annotWanted, func(w geometryKey) bool { return w == key })
				return true
			})
		}
	}
	w := v.worker
	w.mu.Lock()
	if w.cancelPage != nil {
		w.cancelPage()
		w.cancelPage = nil
	}
	w.inAnnotIndex = geometryKey{}
	if delivered {
		w.annotIndex = slices.DeleteFunc(w.annotIndex, func(wanted geometryKey) bool { return wanted == key })
	}
	w.mu.Unlock()
}

func (e *Editor) findCachedAnnotPage(id AnnotationID) int {
	if id == "" {
		return -1
	}
	if e.selected == id && e.selectedPage >= 0 {
		if slices.ContainsFunc(e.annots[e.selectedPage], func(a Annotation) bool { return a.ID == id }) {
			return e.selectedPage
		}
	}
	for page, list := range e.annots {
		if slices.ContainsFunc(list, func(a Annotation) bool { return a.ID == id }) {
			return page
		}
	}
	return -1
}

func (e *Editor) findCachedAnnot(id AnnotationID) (Annotation, bool) {
	if id == "" {
		return Annotation{}, false
	}
	if e.selected == id && e.selectedPage >= 0 {
		if list := e.annots[e.selectedPage]; len(list) > 0 {
			if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == id }); i >= 0 {
				return list[i], true
			}
		}
	}
	for page, list := range e.annots {
		if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == id }); i >= 0 {
			if e.selected == id {
				e.selectedPage = page
			}
			return list[i], true
		}
	}
	return Annotation{}, false
}
