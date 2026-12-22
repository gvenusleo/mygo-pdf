package pdf

import (
	"math"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type dragMode uint8

const (
	dragNone dragMode = iota
	dragInk
	dragShape
	dragCropNew
	dragCropMove
	dragCropResize
	dragMoveAnnot
	dragResizeAnnot
	dragArrowEnd
)

type resizeHandle int8

const handleNone resizeHandle = -1

const (
	handleNW resizeHandle = iota
	handleN
	handleNE
	handleE
	handleSE
	handleS
	handleSW
	handleW
	handleArrowStart
	handleArrowEnd
)

type editDragState struct {
	active       bool
	moved        bool
	mode         dragMode
	page         int
	start        PagePoint
	current      PagePoint
	points       []PagePoint
	annotID      AnnotationID
	origRect     PageRect
	preview      PageRect
	origStart    PagePoint
	origEnd      PagePoint
	previewStart PagePoint
	previewEnd   PagePoint
	origStrokes  [][]PagePoint
	handle       resizeHandle
}

// pendingOverlay keeps a live vector preview on screen after creating, moving,
// or reshaping an annotation until the updated PDFium page raster arrives.
type pendingOverlay struct {
	active    bool
	page      int
	annotID   AnnotationID
	annot     Annotation
	targetRev uint64
}

// dragBaseFrame holds a temporary page bitmap rendered with the moved/edited
// annotation hidden so the original position disappears while dragging/editing.
type dragBaseFrame struct {
	doc     uint64
	page    int
	annotID AnnotationID
	reqID   uint64
	frame   *pageFrame
}

// pendingCropBox holds an adjustable crop rectangle in ToolCrop until confirmed.
type pendingCropBox struct {
	active bool
	page   int
	rect   PageRect
}

func isCropDrag(m dragMode) bool {
	return m == dragCropNew || m == dragCropMove || m == dragCropResize
}

func (e *Editor) onKey(ev ui.KeyEvent) bool {
	if e.v.document == 0 {
		return false
	}
	if e.inlineEdit.active {
		// While an inline TextArea is active, intercept only Escape (so ancestor
		// OnKey cancels cleanly without first deselecting or leaking Cmd+Y/Ctrl+Z).
		if ev.Key == ui.KeyEscape && ev.Mods == 0 {
			e.cancelInlineText()
			return true
		}
		return false
	}
	if e.handleUndoRedoKey(ev) {
		return true
	}
	if ev.Mods == 0 && e.handlePlainEditKey(ev) {
		return true
	}
	if e.handleNudgeKey(ev) {
		return true
	}
	if e.formFocusedPage >= 0 && e.dispatchFormKey(ev) {
		return true
	}
	return false
}

func (e *Editor) handleUndoRedoKey(ev ui.KeyEvent) bool {
	if e.drag.active {
		return false
	}
	cmd := ev.Mods&(ui.Cmd|ui.Ctrl) != 0
	noExtra := ev.Mods&^(ui.Cmd|ui.Ctrl|ui.Shift) == 0
	if !cmd || !noExtra {
		return false
	}
	if ev.Key == ui.KeyZ {
		if ev.Mods&ui.Shift != 0 {
			_ = e.Redo(e.v.docContext)
		} else {
			_ = e.Undo(e.v.docContext)
		}
		return true
	}
	if ev.Key == ui.KeyY && ev.Mods&ui.Shift == 0 {
		_ = e.Redo(e.v.docContext)
		return true
	}
	return false
}

func (e *Editor) handlePlainEditKey(ev ui.KeyEvent) bool {
	switch ev.Key {
	case ui.KeyEnter:
		if e.cropBox.active {
			_ = e.ApplyCrop(e.v.docContext)
			return true
		}
		if e.formFocusedPage < 0 && e.selected != "" {
			if a, ok := e.findCachedAnnot(e.selected); ok && a.Page > 0 {
				if a.Kind == AnnotationTextBox {
					e.beginInlineTextEdit(a.Page-1, a)
					return true
				}
				if a.Kind == AnnotationNote {
					e.beginInlineNoteEdit(a.Page-1, a)
					return true
				}
			}
		}
	case ui.KeyEscape:
		if e.formFocusedPage >= 0 {
			e.blurFormFocus()
			return true
		}
		if e.cropBox.active || isCropDrag(e.drag.mode) {
			e.cropBox = pendingCropBox{}
			e.drag = editDragState{}
			e.overlayRev++
			e.v.redraw()
			return true
		}
		if e.drag.active || e.selected != "" || e.tool != ToolSelect {
			e.clearTransientState(false)
			e.selected = ""
			e.tool = ToolSelect
			e.overlayRev++
			e.v.redraw()
			return true
		}
	case ui.KeyDelete, ui.KeyBackspace:
		if e.formFocusedPage >= 0 {
			return e.dispatchFormKey(ev)
		}
		if e.selected != "" {
			_ = e.DeleteSelected(e.v.docContext)
			return true
		}
	}
	return false
}

func (e *Editor) handleNudgeKey(ev ui.KeyEvent) bool {
	if e.tool != ToolSelect || e.selected == "" || e.formFocusedPage >= 0 || e.drag.active {
		return false
	}
	if ev.Mods&^ui.Shift != 0 {
		return false
	}
	step := float32(1)
	if ev.Mods&ui.Shift != 0 {
		step = 10
	}
	var vx, vy float32
	switch ev.Key {
	case ui.KeyLeft:
		vx = -step
	case ui.KeyRight:
		vx = step
	case ui.KeyUp:
		vy = -step
	case ui.KeyDown:
		vy = step
	default:
		return false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok || !annotMovable(a.Kind) || a.Page <= 0 {
		return false
	}
	dx, dy := rotateDelta(vx, vy, -e.v.rotation)
	page := a.Page - 1
	nextRect := clampRectToPage(e.v.layout.Geometry.Size(page), PageRect{
		X: a.Rect.X + dx, Y: a.Rect.Y + dy, W: a.Rect.W, H: a.Rect.H,
	})
	if nextRect == a.Rect {
		return true
	}
	e.commitMovedAnnotation(page, a, nextRect, nextRect.X-a.Rect.X, nextRect.Y-a.Rect.Y)
	e.overlayRev++
	e.v.redraw()
	return true
}

func (e *Editor) onPagePointer(page int, ev ui.PointerEvent) bool {
	if e.v.document == 0 || page < 0 || page >= len(e.v.pages) {
		return false
	}
	bounds := e.v.layout.page(page)
	if bounds.W <= 0 || bounds.H <= 0 {
		return false
	}
	if e.inlineEdit.active {
		if e.inlineEdit.page == page {
			localBounds := ui.Rect{W: bounds.W, H: bounds.H}
			clickPt := ui.Point{X: ev.X, Y: ev.Y}
			if e.inlineEdit.isNote && e.v.pageToViewRect(page, e.inlineEdit.rect, localBounds).Contains(clickPt) {
				// Clicking the active note's own anchor icon (including double-click) keeps it open.
				return true
			}
			if e.inlineEditorBounds(page, localBounds).Contains(clickPt) {
				return true
			}
		}
		if ev.Kind == ui.PointerPress {
			e.commitInlineText()
		}
		return true
	}
	switch e.tool {
	case ToolSelect:
		return e.onSelectPointer(page, ev, bounds)
	case ToolHighlight, ToolUnderline, ToolStrikeout:
		return e.onMarkupPointer(page, ev, bounds)
	case ToolNote:
		return e.onNotePointer(page, ev, bounds)
	case ToolInk:
		return e.onInkPointer(page, ev, bounds)
	case ToolRect, ToolArrow, ToolTextBox:
		return e.onShapePointer(page, ev, bounds)
	case ToolCrop:
		return e.onCropPointer(page, ev, bounds)
	default:
		return false
	}
}

func (e *Editor) cancelActiveDrag() bool {
	if !e.drag.active {
		return false
	}
	e.drag = editDragState{}
	e.dragBase = dragBaseFrame{}
	e.overlayRev++
	e.v.redraw()
	return true
}

func (e *Editor) onSelectPointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	pt := e.v.viewToPagePoint(page, ev.X, ev.Y, bounds)
	switch ev.Kind {
	case ui.PointerPress:
		return e.onSelectPress(page, ev, pt, e.hitTolerance(page, bounds))
	case ui.PointerMove:
		return e.onSelectMove(page, ev, pt, bounds)
	case ui.PointerRelease:
		return e.onSelectRelease(page, ev, pt)
	case ui.PointerCancel:
		if e.formPointerDown {
			e.formPointerDown = false
			e.dispatchFormPointer(page, 2, pt, ev.Mods)
			return true
		}
		return e.cancelActiveDrag()
	}
	return false
}

func (e *Editor) onSelectPress(page int, ev ui.PointerEvent, pt PagePoint, tol float32) bool {
	if ev.Button == 1 {
		if !e.drag.active {
			if hit, ok := e.hitAnnotation(page, pt, tol); ok {
				e.selected = hit.ID
				e.overlayRev++
				e.v.redraw()
			}
		}
		return false
	}
	if ev.Button != 0 {
		return false
	}
	e.pendingOverlay = pendingOverlay{}
	e.dragBase = dragBaseFrame{}
	if ev.Clicks < 2 && e.tryStartSelectedHandleDrag(page, pt, tol) {
		return true
	}
	if hit, ok := e.hitAnnotation(page, pt, tol); ok {
		if isTextMarkupKind(hit.Kind) {
			// Leave text markups to native text-selection drags; a plain click
			// without drag selects the markup in onSelectClick.
			return false
		}
		return e.handleAnnotHitPress(page, ev, pt, hit)
	}
	if _, ok := e.hitFormField(page, pt); ok {
		e.selected = ""
		e.v.hasSelection = false
		e.formFocusedPage = page
		e.formPointerDown = true
		if e.v.scrollEl.Valid() {
			e.v.scrollEl.Focus()
		}
		e.dispatchFormPointer(page, 1, pt, ev.Mods)
		return true
	}
	if e.formFocusedPage >= 0 {
		e.blurFormFocus()
	}
	if e.selected != "" {
		e.selected = ""
		e.overlayRev++
		e.v.redraw()
	}
	return false
}

func (e *Editor) tryStartSelectedHandleDrag(page int, pt PagePoint, tol float32) bool {
	if e.selected == "" {
		return false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok || a.Page != page+1 {
		return false
	}
	if a.Kind == AnnotationArrow {
		if h := hitArrowHandle(a, pt, tol); h != handleNone {
			e.drag = editDragState{
				active: true, moved: true, mode: dragArrowEnd, page: page,
				start: pt, current: pt, annotID: a.ID, origRect: a.Rect, preview: a.Rect,
				origStart: a.LineStart, origEnd: a.LineEnd,
				previewStart: a.LineStart, previewEnd: a.LineEnd, handle: h,
			}
			e.requestDragBase(page, a.ID)
			e.overlayRev++
			e.v.redraw()
			return true
		}
		return false
	}
	if !annotResizable(a.Kind) {
		return false
	}
	if h := hitResizeHandle(a.Rect, pt, tol); h != handleNone {
		e.drag = editDragState{
			active: true, moved: true, mode: dragResizeAnnot, page: page,
			start: pt, current: pt, annotID: a.ID,
			origRect: a.Rect, preview: a.Rect, handle: h,
		}
		e.requestDragBase(page, a.ID)
		e.overlayRev++
		e.v.redraw()
		return true
	}
	return false
}

func (e *Editor) handleAnnotHitPress(page int, ev ui.PointerEvent, pt PagePoint, hit Annotation) bool {
	e.blurFormFocus()
	if hit.Kind == AnnotationTextBox && ev.Clicks >= 2 {
		e.beginInlineTextEdit(page, hit)
		return true
	}
	e.selected = hit.ID
	e.v.hasSelection = false
	if annotMovable(hit.Kind) {
		e.drag = editDragState{
			active: true, mode: dragMoveAnnot, page: page,
			start: pt, current: pt, annotID: hit.ID,
			origRect: hit.Rect, preview: hit.Rect,
			origStart: hit.LineStart, origEnd: hit.LineEnd,
			origStrokes: cloneStrokes(hit.Strokes),
		}
	}
	e.overlayRev++
	e.v.redraw()
	return true
}

func (e *Editor) onSelectMove(page int, ev ui.PointerEvent, pt PagePoint, bounds ui.Rect) bool {
	if e.formPointerDown && e.formFocusedPage == page {
		e.dispatchFormPointer(page, 0, pt, ev.Mods)
		return true
	}
	if !e.drag.active || e.drag.page != page {
		return false
	}
	e.drag.current = pt
	if e.drag.mode == dragMoveAnnot && !e.drag.moved {
		scale := e.pageScale(page, bounds)
		if float32(math.Hypot(float64(pt.X-e.drag.start.X), float64(pt.Y-e.drag.start.Y)))*scale < 3 {
			return true
		}
		e.drag.moved = true
		e.requestDragBase(page, e.drag.annotID)
	}
	e.applyDragPoint(page, &e.drag, pt, ev.Mods&ui.Shift != 0)
	e.overlayRev++
	e.v.redraw()
	return true
}

func (e *Editor) onSelectRelease(page int, ev ui.PointerEvent, pt PagePoint) bool {
	if e.formPointerDown && e.formFocusedPage == page {
		e.formPointerDown = false
		e.dispatchFormPointer(page, 2, pt, ev.Mods)
		return true
	}
	if !e.drag.active || e.drag.page != page {
		return false
	}
	drag := e.drag
	e.drag = editDragState{}
	e.overlayRev++

	if drag.mode == dragMoveAnnot && !drag.moved {
		e.dragBase = dragBaseFrame{}
		if a, ok := e.findCachedAnnot(drag.annotID); ok && a.Kind == AnnotationNote {
			e.beginInlineNoteEdit(page, a)
			return true
		}
		e.v.redraw()
		return true
	}
	if ev.Window != (ui.Point{}) {
		e.applyDragPoint(page, &drag, pt, ev.Mods&ui.Shift != 0)
	}
	e.commitSelectDrag(page, drag)
	e.v.redraw()
	return true
}

func (e *Editor) applyDragPoint(page int, drag *editDragState, pt PagePoint, shift bool) {
	switch drag.mode {
	case dragMoveAnnot:
		dx, dy := pt.X-drag.start.X, pt.Y-drag.start.Y
		drag.preview = clampRectToPage(e.v.layout.Geometry.Size(page), PageRect{
			X: drag.origRect.X + dx, Y: drag.origRect.Y + dy,
			W: drag.origRect.W, H: drag.origRect.H,
		})
	case dragResizeAnnot:
		clamped := e.clampToPage(page, pt)
		if shift {
			drag.preview = applyResizeHandleProportional(drag.origRect, drag.handle, clamped)
		} else {
			drag.preview = applyResizeHandle(drag.origRect, drag.handle, clamped)
		}
	case dragArrowEnd:
		clamped := e.clampToPage(page, pt)
		if drag.handle == handleArrowStart {
			if shift {
				clamped = e.clampToPage(page, snapArrowAngle(drag.origEnd, clamped))
			}
			drag.previewStart = clamped
		} else {
			if shift {
				clamped = e.clampToPage(page, snapArrowAngle(drag.origStart, clamped))
			}
			drag.previewEnd = clamped
		}
	}
}

func (e *Editor) commitSelectDrag(page int, drag editDragState) {
	a, ok := e.findCachedAnnot(drag.annotID)
	if !ok {
		e.dragBase = dragBaseFrame{}
		return
	}
	if drag.mode == dragArrowEnd {
		if drag.previewStart == drag.origStart && drag.previewEnd == drag.origEnd {
			e.dragBase = dragBaseFrame{}
			return
		}
		sPt, ePt := drag.previewStart, drag.previewEnd
		r := arrowBoundingRect(sPt, ePt, a.StrokeWidth)
		next := a
		next.LineStart, next.LineEnd, next.Rect = sPt, ePt, r
		e.updateCachedAnnot(page, next)
		e.pendingOverlay = pendingOverlay{active: true, page: page, annotID: a.ID, annot: next, targetRev: e.v.pageRevision(page) + 1}
		_ = e.UpdateAnnotation(e.v.docContext, page+1, a.ID, AnnotationPatch{Rect: &r, LineStart: &sPt, LineEnd: &ePt})
		return
	}
	if drag.preview == drag.origRect {
		e.dragBase = dragBaseFrame{}
		return
	}
	dx, dy := drag.preview.X-drag.origRect.X, drag.preview.Y-drag.origRect.Y
	e.commitMovedAnnotation(page, a, drag.preview, dx, dy)
}

func (e *Editor) commitMovedAnnotation(page int, a Annotation, newRect PageRect, dx, dy float32) {
	r := newRect
	patch := AnnotationPatch{Rect: &r}
	next := a
	next.Rect = r
	if a.Kind == AnnotationArrow {
		ns := PagePoint{X: a.LineStart.X + dx, Y: a.LineStart.Y + dy}
		ne := PagePoint{X: a.LineEnd.X + dx, Y: a.LineEnd.Y + dy}
		patch.LineStart, patch.LineEnd = &ns, &ne
		next.LineStart, next.LineEnd = ns, ne
	} else if a.Kind == AnnotationInk && len(a.Strokes) > 0 {
		shifted := translateStrokes(a.Strokes, dx, dy)
		patch.Strokes = &shifted
		next.Strokes = shifted
	}
	// Update UI cache optimistically so rapid arrow-key nudges accumulate cleanly.
	e.updateCachedAnnot(page, next)
	e.pendingOverlay = pendingOverlay{active: true, page: page, annotID: a.ID, annot: next, targetRev: e.v.pageRevision(page) + 1}
	if e.dragBase.frame == nil || e.dragBase.annotID != a.ID {
		e.requestDragBase(page, a.ID)
	}
	_ = e.UpdateAnnotation(e.v.docContext, page+1, a.ID, patch)
}

func (e *Editor) updateCachedAnnot(page int, updated Annotation) {
	list := e.annots[page]
	if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == updated.ID }); i >= 0 {
		list[i] = updated
	}
}

func (e *Editor) onMarkupPointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	if ev.Kind != ui.PointerRelease || !e.v.pointer.down || ev.Button != 0 {
		return false
	}
	e.v.extendSelection(ev.X, ev.Y, bounds)
	e.v.pointer = pointerDrag{}
	if !e.v.hasSelection {
		e.v.redraw()
		return true
	}
	kind := MarkupHighlight
	switch e.tool {
	case ToolUnderline:
		kind = MarkupUnderline
	case ToolStrikeout:
		kind = MarkupStrikeout
	}
	_, _ = e.HighlightSelection(e.v.docContext, kind, e.effectiveColor(e.tool))
	return true
}

func (e *Editor) onNotePointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	if ev.Kind != ui.PointerPress || ev.Button != 0 {
		return ev.Button == 0
	}
	pt := e.clampToPage(page, e.v.viewToPagePoint(page, ev.X, ev.Y, bounds))
	e.beginInlineNoteNew(page, pt)
	return true
}

func (e *Editor) onInkPointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	pt := e.clampToPage(page, e.v.viewToPagePoint(page, ev.X, ev.Y, bounds))
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return false
		}
		e.drag = editDragState{active: true, mode: dragInk, page: page, start: pt, current: pt, points: []PagePoint{pt}}
		e.overlayRev++
		e.v.redraw()
		return true
	case ui.PointerMove:
		if !e.drag.active || e.drag.mode != dragInk || e.drag.page != page {
			return false
		}
		if last := e.drag.points[len(e.drag.points)-1]; math.Hypot(float64(pt.X-last.X), float64(pt.Y-last.Y)) >= 1.2 {
			e.drag.points = append(e.drag.points, pt)
			e.drag.current = pt
			e.overlayRev++
			e.v.redraw()
		}
		return true
	case ui.PointerRelease:
		if !e.drag.active || e.drag.mode != dragInk || e.drag.page != page {
			return false
		}
		if ev.Window != (ui.Point{}) {
			if last := e.drag.points[len(e.drag.points)-1]; math.Hypot(float64(pt.X-last.X), float64(pt.Y-last.Y)) >= 0.5 {
				e.drag.points = append(e.drag.points, pt)
			}
		}
		pts := thinInkStroke(e.drag.points, 0.75)
		e.drag = editDragState{}
		e.overlayRev++
		if len(pts) >= 2 {
			spec := AnnotationSpec{
				Kind:        AnnotationInk,
				Color:       e.effectiveColor(ToolInk),
				StrokeWidth: max(float32(1), e.style.StrokeWidth),
				Strokes:     [][]PagePoint{pts},
			}
			if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
				e.armPendingCreate(page, id, spec)
			}
		}
		e.v.redraw()
		return true
	case ui.PointerCancel:
		return e.cancelActiveDrag()
	}
	return false
}

func (e *Editor) onShapePointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	pt := e.clampToPage(page, e.v.viewToPagePoint(page, ev.X, ev.Y, bounds))
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return false
		}
		e.drag = editDragState{active: true, mode: dragShape, page: page, start: pt, current: pt}
		e.overlayRev++
		e.v.redraw()
		return true
	case ui.PointerMove:
		if !e.drag.active || e.drag.mode != dragShape || e.drag.page != page {
			return false
		}
		if ev.Mods&ui.Shift != 0 {
			pt = e.clampToPage(page, snapShapePoint(e.tool, e.drag.start, pt))
		}
		e.drag.current = pt
		e.drag.preview = rectFromPoints(e.drag.start, pt)
		e.overlayRev++
		e.v.redraw()
		return true
	case ui.PointerRelease:
		if !e.drag.active || e.drag.mode != dragShape || e.drag.page != page {
			return false
		}
		drag := e.drag
		if ev.Window != (ui.Point{}) {
			if ev.Mods&ui.Shift != 0 {
				pt = e.clampToPage(page, snapShapePoint(e.tool, drag.start, pt))
			}
			drag.current = pt
			drag.preview = rectFromPoints(drag.start, pt)
		}
		e.drag = editDragState{}
		e.overlayRev++
		e.commitShapeDrag(page, drag)
		e.v.redraw()
		return true
	case ui.PointerCancel:
		return e.cancelActiveDrag()
	}
	return false
}

func (e *Editor) commitShapeDrag(page int, drag editDragState) {
	r := rectFromPoints(drag.start, drag.current)
	color := e.effectiveColor(e.tool)
	switch e.tool {
	case ToolRect:
		if r.W < 4 || r.H < 4 {
			return
		}
		spec := AnnotationSpec{
			Kind: AnnotationRect, Rect: r, Color: color,
			FillColor: e.style.FillColor, HasFill: e.style.HasFill,
			StrokeWidth: max(float32(1), e.style.StrokeWidth),
		}
		if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
			e.armPendingCreate(page, id, spec)
		}
	case ToolArrow:
		if math.Hypot(float64(drag.current.X-drag.start.X), float64(drag.current.Y-drag.start.Y)) < 6 {
			return
		}
		spec := AnnotationSpec{
			Kind: AnnotationArrow, Color: color,
			StrokeWidth: max(float32(1.5), e.style.StrokeWidth),
			LineStart:   drag.start, LineEnd: drag.current,
		}
		if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
			e.armPendingCreate(page, id, spec)
		}
	case ToolTextBox:
		e.beginInlineTextNew(page, r)
	}
}

func (e *Editor) onCropPointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	pt := e.clampToPage(page, e.v.viewToPagePoint(page, ev.X, ev.Y, bounds))
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return false
		}
		return e.onCropPress(page, pt, e.hitTolerance(page, bounds))
	case ui.PointerMove:
		if !e.drag.active || !isCropDrag(e.drag.mode) || e.drag.page != page {
			return false
		}
		e.updateCropDrag(page, pt)
		e.overlayRev++
		e.v.redraw()
		return true
	case ui.PointerRelease:
		if !e.drag.active || !isCropDrag(e.drag.mode) || e.drag.page != page {
			return false
		}
		if ev.Window != (ui.Point{}) {
			e.updateCropDrag(page, pt)
		}
		r := e.drag.preview
		e.drag = editDragState{}
		if r.W >= 16 && r.H >= 16 {
			e.cropBox = pendingCropBox{active: true, page: page, rect: r}
		} else {
			e.cropBox = pendingCropBox{}
		}
		e.overlayRev++
		e.v.redraw()
		return true
	case ui.PointerCancel:
		return e.cancelActiveDrag()
	}
	return false
}

func (e *Editor) onCropPress(page int, pt PagePoint, tol float32) bool {
	if e.cropBox.active && e.cropBox.page == page {
		if h := hitResizeHandle(e.cropBox.rect, pt, tol); h != handleNone {
			e.drag = editDragState{
				active: true, mode: dragCropResize, page: page, start: pt, current: pt,
				origRect: e.cropBox.rect, preview: e.cropBox.rect, handle: h,
			}
			e.overlayRev++
			e.v.redraw()
			return true
		}
		if rectContains(e.cropBox.rect, pt) {
			e.drag = editDragState{
				active: true, mode: dragCropMove, page: page, start: pt, current: pt,
				origRect: e.cropBox.rect, preview: e.cropBox.rect,
			}
			e.overlayRev++
			e.v.redraw()
			return true
		}
	}
	e.cropBox = pendingCropBox{}
	e.drag = editDragState{active: true, mode: dragCropNew, page: page, start: pt, current: pt}
	e.overlayRev++
	e.v.redraw()
	return true
}

func (e *Editor) updateCropDrag(page int, pt PagePoint) {
	e.drag.current = pt
	switch e.drag.mode {
	case dragCropNew:
		e.drag.preview = rectFromPoints(e.drag.start, pt)
	case dragCropMove:
		dx, dy := pt.X-e.drag.start.X, pt.Y-e.drag.start.Y
		e.drag.preview = clampRectToPage(e.v.layout.Geometry.Size(page), PageRect{
			X: e.drag.origRect.X + dx, Y: e.drag.origRect.Y + dy,
			W: e.drag.origRect.W, H: e.drag.origRect.H,
		})
	case dragCropResize:
		e.drag.preview = applyResizeHandle(e.drag.origRect, e.drag.handle, pt)
	}
}

func (e *Editor) pageCursor(page int, x, y float32) (s.CursorShape, bool) {
	if e.v.document == 0 || page < 0 || page >= len(e.v.pages) {
		return 0, false
	}
	bounds := e.v.layout.page(page)
	switch e.tool {
	case ToolInk, ToolRect, ToolArrow, ToolTextBox, ToolNote:
		return s.CursorCrosshair, true
	case ToolCrop:
		if e.cropBox.active && e.cropBox.page == page && bounds.W > 0 && bounds.H > 0 {
			pt := e.v.viewToPagePoint(page, x, y, bounds)
			if h := hitResizeHandle(e.cropBox.rect, pt, e.hitTolerance(page, bounds)); h != handleNone {
				return handleCursor(h, e.v.rotation), true
			}
			if rectContains(e.cropBox.rect, pt) {
				return s.CursorMove, true
			}
		}
		return s.CursorCrosshair, true
	case ToolHighlight, ToolUnderline, ToolStrikeout:
		return s.CursorText, true
	case ToolSelect:
		return e.selectCursor(page, x, y, bounds)
	}
	return 0, false
}

func (e *Editor) onSelectClick(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	if e.v.document == 0 || page < 0 || page >= len(e.v.pages) || bounds.W <= 0 || bounds.H <= 0 {
		return false
	}
	pt := e.v.viewToPagePoint(page, ev.X, ev.Y, bounds)
	if hit, ok := e.hitAnnotation(page, pt, e.hitTolerance(page, bounds)); ok && isTextMarkupKind(hit.Kind) {
		e.selected = hit.ID
		e.overlayRev++
		e.v.redraw()
		return true
	}
	return false
}

func (e *Editor) canCopySelected() bool {
	if e.selected == "" {
		return false
	}
	a, ok := e.findCachedAnnot(e.selected)
	return ok && (a.Kind == AnnotationTextBox || a.Kind == AnnotationNote)
}

func (e *Editor) copySelected(c *ui.Context) bool {
	if e.selected == "" {
		return false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok || (a.Kind != AnnotationTextBox && a.Kind != AnnotationNote) {
		return false
	}
	if c != nil && a.Contents != "" {
		c.WriteClipboard(a.Contents)
	}
	if a.Kind == AnnotationTextBox {
		cp := a
		e.copiedTextBox = &cp
	} else {
		e.copiedTextBox = nil
	}
	return true
}

func (e *Editor) pasteCopied() bool {
	if e.copiedTextBox == nil || e.v.document == 0 || len(e.v.pages) == 0 || e.EditingText() {
		return false
	}
	page := e.v.currentPage()
	if page < 0 || page >= len(e.v.pages) {
		return false
	}
	src := *e.copiedTextBox
	r := clampRectToPage(e.v.layout.Geometry.Size(page), PageRect{
		X: src.Rect.X + 16, Y: src.Rect.Y + 16, W: src.Rect.W, H: src.Rect.H,
	})
	spec := AnnotationSpec{
		Kind: AnnotationTextBox, Rect: r, Color: src.Color,
		FillColor: src.FillColor, HasFill: src.HasFill,
		FontSize: src.FontSize, FontFamily: src.FontFamily, Contents: src.Contents,
	}
	if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
		e.armPendingCreate(page, id, spec)
		src.Rect = r
		e.copiedTextBox = &src
		e.v.redraw()
		return true
	}
	return false
}

func (e *Editor) clearHoverNote(page int) {
	if e.hoverNote != "" && e.hoverNotePage == page {
		e.hoverNote = ""
		e.hoverNotePage = -1
		e.overlayRev++
		e.v.redraw()
	}
}

func (e *Editor) setHoverNote(page int, id AnnotationID) {
	if e.hoverNote == id && (id == "" || e.hoverNotePage == page) {
		return
	}
	e.hoverNote = id
	if id == "" {
		e.hoverNotePage = -1
	} else {
		e.hoverNotePage = page
	}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) selectCursor(page int, x, y float32, bounds ui.Rect) (s.CursorShape, bool) {
	if bounds.W <= 0 || bounds.H <= 0 {
		return 0, false
	}
	pt := e.v.viewToPagePoint(page, x, y, bounds)
	tol := e.hitTolerance(page, bounds)
	if e.selected != "" {
		if a, ok := e.findCachedAnnot(e.selected); ok && a.Page == page+1 {
			if a.Kind == AnnotationArrow && hitArrowHandle(a, pt, tol) != handleNone {
				e.setHoverNote(page, "")
				return s.CursorCrosshair, true
			}
			if annotResizable(a.Kind) {
				if h := hitResizeHandle(a.Rect, pt, tol); h != handleNone {
					e.setHoverNote(page, "")
					return handleCursor(h, e.v.rotation), true
				}
			}
		}
	}
	if hit, ok := e.hitAnnotation(page, pt, tol); ok {
		if hit.Kind == AnnotationNote && !e.drag.active && !e.inlineEdit.active {
			e.setHoverNote(page, hit.ID)
		} else {
			e.setHoverNote(page, "")
		}
		if annotMovable(hit.Kind) {
			return s.CursorMove, true
		}
		return 0, false
	}
	e.setHoverNote(page, "")
	return 0, false
}
