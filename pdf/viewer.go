// Package pdf provides a native MyGo PDF viewer and opt-in in-memory editor backed by PDFium.
package pdf

import (
	"container/list"
	"context"
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// Viewer holds the state of a single window's PDF viewport. Create a Viewer with
// [NewViewer]. Its zero value is unusable. Call its methods on the window's UI
// thread, except [Viewer.Done], which can be called from any goroutine.
type Viewer struct {
	publish            func(func())
	invalidate         func()
	unbind             func()
	options            Options
	fit                Fit
	loadErr            error
	interactionErr     error
	stopCancellation   func() bool
	nextSubscriber     uint64
	subscribers        map[uint64]func(State)
	lastState          State
	notificationQueued bool
	worker             *worker
	closed             bool
	loadID             uint64
	cancelLoad         context.CancelFunc
	pendingRefresh     func(bool)
	pendingNavigation  *pendingNavigation
	dimensionErrors    map[int]error
	rotation           int
	outlineID          uint64
	metaID             uint64
	cancelOutline      context.CancelFunc
	activeOutline      *outlineJob
	findState          FindState
	cancelFind         context.CancelFunc
	findQuery          string
	findID             uint64
	focusedLink        semanticLinkKey
	findMatch          *pdfium.Match
	document           uint64
	docContext         context.Context
	cancelDoc          context.CancelFunc
	pages              []pageSize
	pageRev            []uint64
	editor             *Editor
	wanted             []rasterKey
	prefetch           rasterKey
	missingBitmaps     int
	metadata           map[int]cachedGeometry
	metadataOrder      []int
	metadataWanted     []geometryKey
	metadataBytes      int
	cache              map[int]cachedPage
	recency            list.List
	cacheSize          int
	tiles              map[rasterKey]cachedPage
	tileKeys           []rasterKey
	tilePreviews       map[int][]rasterKey
	tileBytes          int
	lastScrollY        float32
	scrollingUp        bool
	scale              float64

	scrollState    *ui.ScrollState
	scrollX        float32
	scrollY        float32
	scrollPending  bool
	lastOffsetX    float32
	lastOffsetY    float32
	hasOffset      bool
	contentW       *ui.Signal[float32]
	contentH       *ui.Signal[float32]
	hasDocument    *ui.Signal[bool]
	layoutRev      *ui.Signal[uint64]
	lastOverlayKey overlayLayoutKey
	ctx            *ui.Context
	scrollEl       ui.Element
	contentEl      ui.Element
	overlayEl      ui.Element
	mounted        bool
	mountID        uint64
	placing        bool
	pageNodes      map[pageNodeKey]*pageNode
	placePass      int
	tileRev        uint64
	currentDemand  pageRasterDemand
	cancelZoom     func()
	navigation     pageNavigation
	layout         pageLayout
	width          float32
	height         float32
	gap            float32
	themeGap       float32
	zoom           float32
	zoomGesture    zoomGesture
	measured       bool
	selection      textRange
	pointer        pointerDrag
	hasSelection   bool
}

type overlayLayoutKey struct {
	doc      uint64
	editRev  uint64
	pages    int
	rotation int
	scale    float64
	width    float32
	height   float32
	viewW    float32
	viewH    float32
}

type pageNodeKey struct {
	document uint64
	page     int
}

type pageNode struct {
	el         ui.Element
	cursor     *ui.Signal[s.CursorShape]
	errEl      ui.Element
	errText    string
	textEl     ui.Element
	text       string
	links      map[int]*linkNode
	pass       int
	painted    pagePaintState
	hasPainted bool
}

type pagePaintState struct {
	doc        uint64
	frame      *pageFrame
	data       *geometry
	rotation   int
	w, h       float32
	deferred   bool
	tileAll    bool
	scale      float64
	hasTiles   bool
	tileRev    uint64
	pageX      float32
	pageY      float32
	scrollX    float32
	scrollY    float32
	viewW      float32
	viewH      float32
	match      *pdfium.Match
	hasSel     bool
	selFirst   textPoint
	selLast    textPoint
	overlayRev uint64
}

type linkNode struct {
	el    ui.Element
	label string
	pass  int
}

func newViewer(publish func(func()), getEngine func() (*engine, error)) *Viewer {
	v := &Viewer{
		publish: publish, zoom: 1, width: 640, scale: 1,
		scrollState: ui.NewScrollState(),
		contentW:    ui.NewSignal[float32](0).OwnedWrite(),
		contentH:    ui.NewSignal[float32](0).OwnedWrite(),
		hasDocument: ui.NewSignal(false).OwnedWrite(),
		cache:       make(map[int]cachedPage), tiles: make(map[rasterKey]cachedPage),
		worker: &worker{
			wake: make(chan struct{}, 1), stop: make(chan struct{}),
			done: make(chan struct{}), getEngine: getEngine,
		},
	}
	go v.run()
	return v
}

func (v *Viewer) ensureViewState() {
	if v.scrollState == nil {
		v.scrollState = ui.NewScrollState()
	}
	if v.contentW == nil {
		v.contentW = ui.NewSignal[float32](v.layout.Width).OwnedWrite()
	}
	if v.contentH == nil {
		v.contentH = ui.NewSignal[float32](v.layout.Height).OwnedWrite()
	}
	if v.layoutRev == nil {
		v.layoutRev = ui.NewSignal[uint64](0).OwnedWrite()
	}
	if v.hasDocument == nil {
		v.hasDocument = ui.NewSignal(len(v.pages) > 0).OwnedWrite()
	} else {
		v.hasDocument.Set(len(v.pages) > 0)
	}
}

func (v *Viewer) setScale(scale float64) bool {
	if math.IsNaN(scale) || math.IsInf(scale, 0) || scale <= 0 {
		scale = 1
	}
	scale = max(0.25, min(16, scale))
	if v.scale == scale {
		return false
	}
	v.scale = scale
	return true
}

func (v *Viewer) finishLoad(doc *document, plan loadPlan, frames []*pageFrame, err error) bool {
	v.stopLoad()
	v.loadErr = err
	if err != nil {
		v.notify()
		return false
	}
	if v.cancelDoc != nil {
		v.cancelDoc()
	}
	page := v.selectedPage()
	if v.document == 0 {
		page = 1
	}
	v.docContext, v.cancelDoc = context.WithCancel(context.Background())
	v.document, v.pages, v.pageRev = doc.ID, doc.Pages, nil
	if v.editor != nil {
		v.editor.resetForDocument(doc.ID, doc.CanModify(), doc.CanAssemble(), doc.CanAnnotate(), doc.CanFillForms())
	}
	v.pendingNavigation, v.dimensionErrors = nil, nil
	v.worker.startDimensions(plan, v.docContext)
	v.hasSelection, v.pointer = false, pointerDrag{}
	v.layout = plan.layout
	scrollX := min(v.scrollX, max(0, v.layout.Width-v.width))
	v.setScroll(scrollX, plan.y)
	v.navigation = pageNavigation{}
	if page = min(page, len(v.pages)); page > 0 {
		first, last := v.visiblePages()
		if page-1 >= first && page-1 <= last {
			v.navigation = pageNavigation{page: page, y: v.scrollY}
		}
	}
	v.lastScrollY = v.scrollY
	v.setRasterDemand(nil, -1, 0, nil)
	v.stopZoomGesture()
	v.interactionErr = nil
	v.resetMetadata()
	v.clearTiles()
	// Install only images from the new document so its text and links match the display.
	first, last := frames[0].key.Page, frames[len(frames)-1].key.Page
	for page := range v.cache {
		if page < first || page > last {
			v.removePage(page)
		}
	}
	for _, frame := range frames {
		v.cachePage(frame)
	}
	v.syncView()
	v.notify()
	return true
}

// Clear cancels the active load and releases the displayed document.
func (v *Viewer) Clear() {
	if v.closed {
		return
	}
	v.stopLoad()
	v.loadID++
	v.loadErr = nil
	v.clearDocument()
	v.redraw()
}

func (v *Viewer) clearDocument() {
	v.cancelOutlineRequest()
	v.clearFind()
	if v.cancelDoc != nil {
		v.cancelDoc()
		v.docContext, v.cancelDoc = nil, nil
	}
	v.document, v.pages, v.pageRev, v.wanted = 0, nil, nil, nil
	if v.editor != nil {
		v.editor.resetForDocument(0, false, false, false, false)
	}
	v.prefetch = rasterKey{}
	v.missingBitmaps = 0
	v.interactionErr = nil
	v.resetMetadata()
	v.pendingNavigation, v.dimensionErrors, v.rotation = nil, nil, 0
	v.layout, v.zoom = pageLayout{}, 1
	v.stopZoomGesture()
	v.navigation = pageNavigation{}
	v.setScroll(0, 0)
	v.lastScrollY, v.scrollingUp = 0, false
	v.hasSelection, v.pointer = false, pointerDrag{}
	clear(v.cache)
	v.clearTiles()
	v.recency.Init()
	v.cacheSize = 0
	v.worker.reset()
}

// Close stops the viewer without waiting on the UI thread.
func (v *Viewer) Close() {
	if !v.closed {
		v.closed = true
		v.stopLoad()
		v.clearDocument()
		v.syncView()
		v.stopZoomGesture()
		clear(v.subscribers)
		if v.unbind != nil {
			v.unbind()
			v.unbind = nil
		}
		close(v.worker.stop)
	}
}

// Done closes when the worker has released the native document. It can be used from any goroutine.
func (v *Viewer) Done() <-chan struct{} { return v.worker.done }
