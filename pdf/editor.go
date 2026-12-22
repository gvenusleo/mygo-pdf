package pdf

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/layout"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// Editor manages in-memory PDF editing bound to one [Viewer] on the window's UI thread.
type Editor struct {
	v               *Viewer
	document        uint64
	tool            Tool
	style           ToolStyle
	customColor     bool
	selected        AnnotationID
	revision        uint64
	nextID          uint64
	nextReq         uint64
	err             error
	histSnap        historySnapshot
	annots          map[int][]Annotation
	annotReq        map[int]uint64
	formFields      map[int][]FormField
	formReq         map[int]uint64
	formFocusedPage int
	formTextFocused bool
	formPointerDown bool
	formFocusGen    uint64
	overlayRev      uint64
	drag            editDragState
	pendingOverlay  pendingOverlay
	dragBase        dragBaseFrame
	cropBox         pendingCropBox
	inlineEdit      inlineTextEdit
	hoverNote       AnnotationID
	hoverNotePage   int
	copiedTextBox   *Annotation

	// Owned exclusively by the worker goroutine; never touched on the UI thread.
	workerHistory    editHistory
	workerHistoryDoc uint64
	formStashPage    int
	formStashID      uint64
	formStashDirty   bool
}

func newEditor(v *Viewer) *Editor {
	return &Editor{
		v:               v,
		style:           DefaultToolStyle(),
		annots:          make(map[int][]Annotation),
		annotReq:        make(map[int]uint64),
		formFields:      make(map[int][]FormField),
		formReq:         make(map[int]uint64),
		formFocusedPage: -1,
		hoverNotePage:   -1,
		workerHistory:   newEditHistory(maxUndoHistory),
		formStashPage:   -1,
	}
}

func (e *Editor) resetForDocument(doc uint64) {
	e.clearTransientState(false)
	e.document = doc
	e.selected = ""
	e.err = nil
	e.histSnap = historySnapshot{}
	e.copiedTextBox = nil
	e.resetFormFocusUI()
	clear(e.annots)
	clear(e.annotReq)
	clear(e.formFields)
	clear(e.formReq)
	e.overlayRev++
}

func (e *Editor) resetFormFocusUI() {
	e.formFocusedPage = -1
	e.formTextFocused = false
	e.formPointerDown = false
	e.formFocusGen++
}

func (e *Editor) clearTransientState(keepOverlay bool) {
	e.detachInlineTextEl()
	e.inlineEdit = inlineTextEdit{}
	e.drag = editDragState{}
	e.cropBox = pendingCropBox{}
	e.hoverNote = ""
	e.hoverNotePage = -1
	if !keepOverlay {
		e.pendingOverlay = pendingOverlay{}
		e.dragBase = dragBaseFrame{}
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
		if p := e.findCachedAnnotPage(e.selected); p >= 0 {
			selPage = p + 1
		}
	}
	return EditState{
		Enabled:        true,
		Revision:       e.revision,
		Dirty:          e.histSnap.dirty,
		CanUndo:        e.histSnap.canUndo,
		CanRedo:        e.histSnap.canRedo,
		Tool:           e.tool,
		Selected:       e.selected,
		SelectedPage:   selPage,
		HasPendingCrop: e.cropBox.active,
		Err:            e.err,
	}
}

// SelectedAnnotation returns a copy of the currently selected annotation from
// the viewer's UI-thread cache, or false when nothing is selected.
func (e *Editor) SelectedAnnotation() (Annotation, bool) {
	if e == nil || e.v.closed || e.selected == "" {
		return Annotation{}, false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok {
		return Annotation{}, false
	}
	a.Quads = slices.Clone(a.Quads)
	a.Strokes = cloneStrokes(a.Strokes)
	return a, true
}

// EditingText reports whether an on-page inline text/note editor or an
// interactive AcroForm text field currently owns text input.
func (e *Editor) EditingText() bool {
	if e == nil || e.v.closed {
		return false
	}
	return e.inlineEdit.active || e.formTextFocused
}

func (e *Editor) checkReady() error {
	if e == nil || e.v == nil || e.v.closed || e.v.document == 0 || len(e.v.pages) == 0 {
		return ErrNotEditable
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
	e.nextID++
	return AnnotationID(fmt.Sprintf("mygo-%d-%d", e.document, e.nextID))
}

// linkContext returns a context canceled when either ctx or the active document
// context (including Viewer.Close) is canceled, plus the non-nil caller context
// safe to pass to UI-thread delivery after cleanup runs.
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

// SetTool selects the active interactive editing tool.
func (e *Editor) SetTool(tool Tool) {
	if e == nil || e.v.closed || tool > ToolCrop {
		return
	}
	committedOverlay := false
	if e.inlineEdit.active {
		e.commitInlineText()
		committedOverlay = e.pendingOverlay.active
	}
	if tool != ToolSelect {
		e.blurFormFocus()
		e.selected = ""
	}
	e.v.pointer = pointerDrag{}
	if e.tool == tool && !e.drag.active && (tool != ToolCrop || e.cropBox.active) {
		return
	}
	e.tool = tool
	e.clearTransientState(committedOverlay)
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

// ApplyCrop commits the active interactive crop box staged in [ToolCrop].
// Returns [ErrNotFound] when no crop box is staged.
func (e *Editor) ApplyCrop(ctx context.Context) error {
	if err := e.checkReady(); err != nil {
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
func (e *Editor) SetToolStyle(style ToolStyle) {
	if e == nil || e.v.closed {
		return
	}
	e.style = style
	e.customColor = style.Color.A > 0
}

func (e *Editor) effectiveColor(tool Tool) RGBA {
	if e.customColor && e.style.Color.A > 0 {
		c := e.style.Color
		switch tool {
		case ToolHighlight:
			if c.A > 160 {
				c.A = 128
			}
		case ToolUnderline, ToolStrikeout:
			if c.A < 200 {
				c.A = 255
			}
		}
		return c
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
	case ToolInk, ToolArrow:
		return RGBA{R: 220, G: 38, B: 38, A: 255}
	case ToolRect:
		return RGBA{R: 37, G: 99, B: 235, A: 255}
	case ToolTextBox:
		return RGBA{R: 20, G: 20, B: 20, A: 255}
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
	e.selected = id
	e.overlayRev++
	e.v.redraw()
}

// MarkSaved records the current edit revision as clean. Call it on the UI thread
// after persisting bytes returned by [Editor.Save].
func (e *Editor) MarkSaved() {
	if e == nil || e.v.closed || e.v.document == 0 {
		return
	}
	e.histSnap.dirty = false
	e.resetFormFocusUI()
	docID := e.v.document
	e.v.worker.submitEdit(&editJob{
		ctx:      context.Background(),
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(context.Background(), eng, doc)
			e.workerHistory.markSaved()
			snap := e.workerHistory.snapshot()
			e.v.deliver(context.Background(), func() bool {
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
	if err := e.checkReady(); err != nil {
		return err
	}
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return linked.Err()
	}
	e.commitInlineText()
	docID := e.v.document
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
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
			e.publishResult(orig, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
	return nil
}

// Redo re-applies the most recently undone edit step in strict FIFO order on the worker.
func (e *Editor) Redo(ctx context.Context) error {
	if err := e.checkReady(); err != nil {
		return err
	}
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return linked.Err()
	}
	e.commitInlineText()
	docID := e.v.document
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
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
			e.publishResult(orig, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
	return nil
}

// Save serializes the current in-memory PDF to w without modifying the original source.
// It executes in FIFO order after any queued edits and invokes onDone on the UI thread.
func (e *Editor) Save(ctx context.Context, w io.Writer, opts SaveOptions, onDone func(error)) uint64 {
	if err := e.checkReady(); err != nil || w == nil {
		return 0
	}
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return 0
	}
	e.commitInlineText()
	e.resetFormFocusUI()
	e.nextReq++
	reqID, docID := e.nextReq, e.v.document
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			err := eng.Save(linked, doc, w, pdfium.SaveOptions{
				Incremental: opts.Incremental,
				Version:     opts.Version,
			})
			e.v.deliver(orig, func() bool {
				if e.v.document != docID {
					return false
				}
				e.err = err
				e.v.notify()
				if onDone != nil {
					onDone(err)
				}
				return true
			})
		},
	})
	return reqID
}

func (e *Editor) submitMutation(ctx context.Context, docID uint64, fn func(context.Context, *engine, *document) (editOutcome, historyOp, error)) {
	e.commitInlineText()
	orig, linked, cleanup := e.linkContext(ctx)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(linked, eng, doc)
			outcome, op, err := fn(linked, eng, doc)
			if err == nil {
				dropped := e.workerHistory.push(op)
				eng.DropStashedPages(doc, dropped)
			}
			e.publishResult(orig, docID, outcome, e.workerHistory.snapshot(), err)
		},
	})
}

func (e *Editor) publishResult(ctx context.Context, docID uint64, outcome editOutcome, snap historySnapshot, err error) {
	e.v.deliver(ctx, func() bool {
		if e.v.document != docID {
			return false
		}
		e.err = err
		e.histSnap = snap
		if err != nil {
			e.pendingOverlay = pendingOverlay{}
			e.dragBase = dragBaseFrame{}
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
		e.clearTransientState(false)
		e.v.applyStructuralEdit(outcome.pages, outcome.oldToNew, outcome.dirtyPages)
		clear(e.annots)
		clear(e.annotReq)
		clear(e.formFields)
		clear(e.formReq)
	} else if outcome.clearOverlay {
		e.pendingOverlay = pendingOverlay{}
		e.dragBase = dragBaseFrame{}
		if e.drag.active {
			e.drag = editDragState{}
		}
	}
	if outcome.pages == nil && len(outcome.dirtyPages) > 0 {
		e.v.invalidatePages(outcome.dirtyPages)
	}
	for page, list := range outcome.annots {
		e.annots[page] = list
		e.annotReq[page] = e.v.pageRevision(page)
	}
	for page, fields := range outcome.formFields {
		e.formFields[page] = fields
		e.formReq[page] = e.v.pageRevision(page)
	}
	if outcome.selected != nil {
		e.selected = *outcome.selected
	}
	e.overlayRev++
	e.v.redraw()
}

// applyStructuralEdit updates viewer layout and remaps untouched page caches
// when pages are inserted, deleted, reordered, rotated, or resized. It preserves
// incremental geometry for reader-backed documents with unmeasured pages.
func (v *Viewer) applyStructuralEdit(newPages []pageSize, oldToNew []int, dirtyPages []int) {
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
			v.evictPageMetadataAndErrors(p)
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
	v.findMatch = nil
	v.findState.Page = 0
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
	newMeta := make(map[int]cachedGeometry, len(v.metadata))
	var newMetaOrder []int
	var newCacheSize, newMetaBytes int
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
		if entry, ok := v.metadata[oldIdx]; ok {
			newMeta[newIdx] = entry
			newMetaOrder = append(newMetaOrder, newIdx)
			newMetaBytes += entry.bytes
		}
	}
	v.pageRev = newRev
	v.cache, v.cacheSize = newCache, newCacheSize
	v.metadata, v.metadataOrder, v.metadataBytes = newMeta, newMetaOrder, newMetaBytes
	v.dimensionErrors = nil
}

func (e *Editor) ensureVisibleAnnotations(first, last int) {
	if e.v.document == 0 || len(e.v.pages) == 0 || e.v.docContext == nil {
		return
	}
	docID, docCtx := e.v.document, e.v.docContext
	for page := first; page <= last; page++ {
		rev := e.v.pageRevision(page)
		needAnnots := false
		if reqRev, ok := e.annotReq[page]; !ok || reqRev != rev {
			needAnnots = true
			e.annotReq[page] = rev
		}
		needForms := false
		if reqRev, ok := e.formReq[page]; !ok || reqRev != rev {
			needForms = true
			e.formReq[page] = rev
		}
		if !needAnnots && !needForms {
			continue
		}
		e.v.worker.submitEdit(&editJob{
			ctx:      docCtx,
			document: docID,
			run: func(eng *engine, doc *document) {
				if doc == nil || doc.ID != docID || docCtx.Err() != nil {
					return
				}
				var list []Annotation
				var annotOK bool
				if needAnnots {
					if raw, err := eng.ListAnnotations(docCtx, doc, page); err == nil {
						list, annotOK = convertAnnotations(raw), true
					}
				}
				var forms []FormField
				var formOK bool
				if needForms {
					if rawForms, err := eng.ListFormFields(docCtx, doc, page); err == nil {
						forms, formOK = convertFormFields(rawForms), true
					}
				}
				if !annotOK && !formOK {
					return
				}
				e.v.deliver(docCtx, func() bool {
					if e.v.document != docID || e.v.pageRevision(page) != rev {
						return false
					}
					if annotOK {
						e.annots[page] = list
					}
					if formOK {
						e.formFields[page] = forms
					}
					return true
				})
			},
		})
	}
}

func (e *Editor) appendContextMenu(m *ui.Menu, valid func() bool) {
	labels := e.v.options.Labels
	if e.v.hasSelection {
		m.Separator()
		m.Item(cmp.Or(labels.Highlight, "Highlight")).OnClick(func() {
			if valid() {
				_, _ = e.HighlightSelection(e.v.docContext, MarkupHighlight, RGBA{})
			}
		})
		m.Item(cmp.Or(labels.Underline, "Underline")).OnClick(func() {
			if valid() {
				_, _ = e.HighlightSelection(e.v.docContext, MarkupUnderline, RGBA{})
			}
		})
		m.Item(cmp.Or(labels.Strikeout, "Strikeout")).OnClick(func() {
			if valid() {
				_, _ = e.HighlightSelection(e.v.docContext, MarkupStrikeout, RGBA{})
			}
		})
	}
	if e.selected != "" {
		m.Separator()
		m.Item(cmp.Or(labels.DeleteAnnotation, "Delete annotation")).OnClick(func() {
			if valid() {
				_ = e.DeleteSelected(e.v.docContext)
			}
		})
	}
}

func (e *Editor) findCachedAnnotPage(id AnnotationID) int {
	for page, list := range e.annots {
		if slices.ContainsFunc(list, func(a Annotation) bool { return a.ID == id }) {
			return page
		}
	}
	return -1
}

func (e *Editor) findCachedAnnot(id AnnotationID) (Annotation, bool) {
	for _, list := range e.annots {
		if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == id }); i >= 0 {
			return list[i], true
		}
	}
	return Annotation{}, false
}
