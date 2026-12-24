package pdf

import (
	"fmt"
	"image"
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
	dragImage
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

// pendingOverlay keeps a live vector or bitmap preview on screen after creating,
// moving, or reshaping an annotation until the updated PDFium raster arrives.
type pendingOverlay struct {
	page      int
	annotID   AnnotationID
	annot     Annotation
	bitmap    *ui.Bitmap
	isMove    bool
	targetRev uint64
}

// dragBaseFrame holds a local PDFium under-patch (page region without the
// target annotation) and optional transparent PDFium sprite (only that
// annotation) rendered on the exact pixel grid of fullSize.
type dragBaseFrame struct {
	doc      uint64
	page     int
	pageRev  uint64
	annotID  AnnotationID
	reqID    uint64
	rotation int
	origRect PageRect
	fullSize image.Point
	region   image.Rectangle
	under    *ui.Bitmap
	sprite   *ui.Bitmap
}

func (b *dragBaseFrame) ready() bool {
	return b != nil && b.under != nil && b.fullSize.X > 0 && b.fullSize.Y > 0 && !b.region.Empty()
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

func hasReleaseCoords(ev ui.PointerEvent) bool {
	return ev.Window != (ui.Point{}) || ev.X != 0 || ev.Y != 0
}

func (e *Editor) onKey(ev ui.KeyEvent) bool {
	if e.v.document == 0 {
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
			if a, ok := e.findCachedAnnot(e.selected); ok && a.Page > 0 && (a.Kind == AnnotationTextBox || a.Kind == AnnotationNote) {
				ac := cloneAnnotationCopy(a)
				e.requestHostEdit(EditRequest{Page: ac.Page, Kind: ac.Kind, Rect: ac.Rect, Annotation: &ac})
				return true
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
		if e.drag.active || e.selected != "" || e.tool != ToolSelect || e.pendingImage != nil {
			e.clearTransientState(false)
			e.setSelected("", -1)
			e.pendingImage = nil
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
	sz := e.v.layout.Geometry.Size(page)
	padded := isLineKind(a.Kind) || a.Kind == AnnotationInk
	nextRect, dx, dy := clampMovedRect(sz, a.Rect, dx, dy, padded)
	if nearlyEqual(dx, 0) && nearlyEqual(dy, 0) {
		return true
	}
	e.commitMovedAnnotationWithKey(page, a, nextRect, dx, dy, fmt.Sprintf("nudge:%d:%s", page, a.ID))
	e.overlayRev++
	e.v.repaintPageOverlay(page)
	return true
}

func clampMovedRect(sz pageSize, orig PageRect, dx, dy float32, padded bool) (PageRect, float32, float32) {
	if padded {
		// Clamp only the applied delta so padded line/arrow/ink bounding boxes near
		// page edges do not jump sideways when nudged or dragged.
		if sz.Width > 0 {
			if orig.X+dx < -20 {
				dx = -20 - orig.X
			} else if orig.X+orig.W+dx > sz.Width+20 {
				dx = sz.Width + 20 - (orig.X + orig.W)
			}
		}
		if sz.Height > 0 {
			if orig.Y+dy < -20 {
				dy = -20 - orig.Y
			} else if orig.Y+orig.H+dy > sz.Height+20 {
				dy = sz.Height + 20 - (orig.Y + orig.H)
			}
		}
		return PageRect{X: orig.X + dx, Y: orig.Y + dy, W: orig.W, H: orig.H}, dx, dy
	}
	next := clampRectToPage(sz, PageRect{
		X: orig.X + dx, Y: orig.Y + dy, W: orig.W, H: orig.H,
	})
	return next, next.X - orig.X, next.Y - orig.Y
}

func (e *Editor) onPagePointer(page int, ev ui.PointerEvent) bool {
	if e.v.document == 0 || page < 0 || page >= len(e.v.pages) {
		return false
	}
	bounds := e.v.layout.page(page)
	if bounds.W <= 0 || bounds.H <= 0 {
		return false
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
	case ToolRect, ToolCircle, ToolLine, ToolArrow, ToolTextBox:
		return e.onShapePointer(page, ev, bounds)
	case ToolImage:
		return e.onImagePointer(page, ev, bounds)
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
	page := e.drag.page
	e.drag = editDragState{}
	if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
	}
	e.overlayRev++
	e.v.repaintPageOverlay(page)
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
				e.setSelected(hit.ID, page)
				e.overlayRev++
				e.v.repaintPageOverlay(page)
			}
		}
		return false
	}
	if ev.Button != 0 {
		return false
	}
	if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
	}
	if ev.Clicks < 2 && e.tryStartSelectedHandleDrag(page, pt, tol) {
		return true
	}
	// Check non-markup annotations first so a highlight sitting above a note, shape,
	// or form field never blocks clicking the underlying control.
	if hit, ok := e.hitAnnotationFilter(page, pt, tol, true); ok {
		return e.handleAnnotHitPress(page, ev, pt, hit)
	}
	if f, ok := e.hitFormField(page, pt); ok {
		e.setSelected("", -1)
		e.v.hasSelection = false
		e.formFocusedPage = page
		e.formPointerDown = true
		// Optimistically mark text focus so immediate keystrokes are not dropped or
		// misrouted to zoom shortcuts before the worker round-trip completes.
		e.formTextFocused = f.Type == FormFieldTextField || f.Type == FormFieldComboBox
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
		e.setSelected("", -1)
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
	if isLineKind(a.Kind) {
		if h := hitArrowHandle(a, pt, tol); h != handleNone {
			e.drag = editDragState{
				active: true, moved: true, mode: dragArrowEnd, page: page,
				start: pt, current: pt, annotID: a.ID, origRect: a.Rect, preview: a.Rect,
				origStart: a.LineStart, origEnd: a.LineEnd,
				previewStart: a.LineStart, previewEnd: a.LineEnd, handle: h,
			}
			e.requestDragBase(page, a.ID, false)
			e.overlayRev++
			e.v.repaintPageOverlay(page)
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
		e.requestDragBase(page, a.ID, a.Kind == AnnotationImage)
		e.overlayRev++
		e.v.repaintPageOverlay(page)
		return true
	}
	return false
}

func (e *Editor) handleAnnotHitPress(page int, ev ui.PointerEvent, pt PagePoint, hit Annotation) bool {
	e.blurFormFocus()
	if (hit.Kind == AnnotationTextBox || hit.Kind == AnnotationNote) && ev.Clicks >= 2 {
		e.setSelected(hit.ID, page)
		e.v.hasSelection = false
		e.overlayRev++
		e.v.redraw()
		ac := cloneAnnotationCopy(hit)
		e.requestHostEdit(EditRequest{Page: page + 1, Kind: ac.Kind, Rect: ac.Rect, Annotation: &ac})
		return true
	}
	e.setSelected(hit.ID, page)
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
		e.requestDragBase(page, e.drag.annotID, true)
	}
	e.applyDragPoint(page, &e.drag, pt, ev.Mods&ui.Shift != 0)
	e.overlayRev++
	e.v.repaintPageOverlay(page)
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
		e.v.redraw()
		return true
	}
	if hasReleaseCoords(ev) {
		e.applyDragPoint(page, &drag, pt, ev.Mods&ui.Shift != 0)
	}
	e.commitSelectDrag(page, drag)
	e.v.redraw()
	return true
}

func (e *Editor) applyDragPoint(page int, drag *editDragState, pt PagePoint, shift bool) {
	sz := e.v.layout.Geometry.Size(page)
	switch drag.mode {
	case dragMoveAnnot:
		dx, dy := pt.X-drag.start.X, pt.Y-drag.start.Y
		padded := false
		if a, ok := e.findCachedAnnot(drag.annotID); ok {
			padded = isLineKind(a.Kind) || a.Kind == AnnotationInk
		}
		drag.preview, _, _ = clampMovedRect(sz, drag.origRect, dx, dy, padded)
	case dragResizeAnnot:
		clamped := e.clampToPage(page, pt)
		if shift {
			drag.preview = applyResizeHandleProportional(drag.origRect, drag.handle, clamped, sz)
		} else {
			drag.preview = clampRectToPage(sz, applyResizeHandle(drag.origRect, drag.handle, clamped))
		}
	case dragArrowEnd:
		clamped := e.clampToPage(page, pt)
		if drag.handle == handleArrowStart {
			if shift {
				clamped = snapArrowAngle(drag.origEnd, clamped, sz)
			}
			drag.previewStart = clamped
		} else {
			if shift {
				clamped = snapArrowAngle(drag.origStart, clamped, sz)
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
		if nearlyEqual(drag.previewStart.X, drag.origStart.X) && nearlyEqual(drag.previewStart.Y, drag.origStart.Y) &&
			nearlyEqual(drag.previewEnd.X, drag.origEnd.X) && nearlyEqual(drag.previewEnd.Y, drag.origEnd.Y) {
			if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
				e.dragBase = dragBaseFrame{}
			}
			return
		}
		sPt, ePt := drag.previewStart, drag.previewEnd
		r := lineBoundingRect(sPt, ePt, a.StrokeWidth, a.Kind == AnnotationArrow)
		next := a
		next.LineStart, next.LineEnd, next.Rect = sPt, ePt, r
		e.updateCachedAnnot(page, next)
		e.addPendingOverlay(pendingOverlay{page: page, annotID: a.ID, annot: next, targetRev: e.bumpPendingTargetRev(page)})
		if err := e.UpdateAnnotation(e.v.docContext, page+1, a.ID, AnnotationPatch{Rect: &r, LineStart: &sPt, LineEnd: &ePt}); err != nil {
			e.removePendingOverlay(page, a.ID)
			if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
				e.dragBase = dragBaseFrame{}
			}
			e.updateCachedAnnot(page, a)
		}
		return
	}
	if nearlyEqual(drag.preview.X, drag.origRect.X) && nearlyEqual(drag.preview.Y, drag.origRect.Y) &&
		nearlyEqual(drag.preview.W, drag.origRect.W) && nearlyEqual(drag.preview.H, drag.origRect.H) {
		if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
			e.dragBase = dragBaseFrame{}
		}
		return
	}
	dx, dy := drag.preview.X-drag.origRect.X, drag.preview.Y-drag.origRect.Y
	e.commitMovedAnnotationWithKey(page, a, drag.preview, dx, dy, "")
}

func (e *Editor) commitMovedAnnotationWithKey(page int, a Annotation, newRect PageRect, dx, dy float32, coalesceKey string) {
	r := newRect
	patch := AnnotationPatch{Rect: &r}
	next := a
	next.Rect = r
	if isLineKind(a.Kind) {
		ns := PagePoint{X: a.LineStart.X + dx, Y: a.LineStart.Y + dy}
		ne := PagePoint{X: a.LineEnd.X + dx, Y: a.LineEnd.Y + dy}
		patch.LineStart, patch.LineEnd = &ns, &ne
		next.LineStart, next.LineEnd = ns, ne
	} else if a.Kind == AnnotationInk && len(a.Strokes) > 0 {
		shifted := translateStrokes(a.Strokes, dx, dy)
		patch.Strokes = &shifted
		next.Strokes = shifted
	}
	isMove := r.W == a.Rect.W && r.H == a.Rect.H
	// Request dragBase BEFORE updating the cached annotation so origRect and
	// region reflect the pre-move geometry currently rendered in PDFium.
	needSprite := isMove || a.Kind == AnnotationImage
	if !e.hasActiveDragBase(page, a.ID, needSprite) {
		e.requestDragBase(page, a.ID, needSprite)
	}
	e.updateCachedAnnot(page, next)
	e.addPendingOverlay(pendingOverlay{page: page, annotID: a.ID, annot: next, isMove: isMove, targetRev: e.bumpPendingTargetRev(page)})
	if err := e.updateAnnotationWithKey(e.v.docContext, page+1, a.ID, patch, coalesceKey); err != nil {
		e.removePendingOverlay(page, a.ID)
		if !e.dragBaseNeeded(e.dragBase.page, e.dragBase.annotID) {
			e.dragBase = dragBaseFrame{}
		}
		e.updateCachedAnnot(page, a)
	}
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
	const iconSize = 20
	r := clampRectToPage(e.v.layout.Geometry.Size(page), PageRect{
		X: pt.X - iconSize/2, Y: pt.Y - iconSize/2, W: iconSize, H: iconSize,
	})
	spec := AnnotationSpec{Kind: AnnotationNote, Rect: r, Color: e.effectiveColor(ToolNote)}
	var created *Annotation
	if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
		e.armPendingCreate(page, id, spec)
		e.setSelected(id, page)
		note := Annotation{
			ID: id, Page: page + 1, Kind: AnnotationNote,
			Rect: r, Color: spec.Color, Editable: true,
		}
		created = &note
	}
	e.tool = ToolSelect
	e.overlayRev++
	e.v.redraw()
	if created != nil {
		e.requestHostEdit(EditRequest{Page: page + 1, Kind: AnnotationNote, Rect: r, Annotation: created})
	}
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
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerMove:
		if !e.drag.active || e.drag.mode != dragInk || e.drag.page != page {
			return false
		}
		if last := e.drag.points[len(e.drag.points)-1]; math.Hypot(float64(pt.X-last.X), float64(pt.Y-last.Y)) >= 1.0 {
			e.drag.points = append(e.drag.points, pt)
			e.drag.current = pt
			e.overlayRev++
			e.v.repaintPageOverlay(page)
		}
		return true
	case ui.PointerRelease:
		if !e.drag.active || e.drag.mode != dragInk || e.drag.page != page {
			return false
		}
		if hasReleaseCoords(ev) {
			if last := e.drag.points[len(e.drag.points)-1]; math.Hypot(float64(pt.X-last.X), float64(pt.Y-last.Y)) >= 0.5 {
				e.drag.points = append(e.drag.points, pt)
			}
		}
		// Keep a sub-pixel simplification tolerance so smooth freehand curves
		// do not visibly flatten or deform when releasing the pointer.
		pts := thinInkStroke(e.drag.points, 0.15)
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
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerMove:
		if !e.drag.active || e.drag.mode != dragShape || e.drag.page != page {
			return false
		}
		if ev.Mods&ui.Shift != 0 {
			pt = snapShapePoint(e.tool, e.drag.start, pt, e.v.layout.Geometry.Size(page))
		}
		e.drag.current = pt
		e.drag.preview = rectFromPoints(e.drag.start, pt)
		e.overlayRev++
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerRelease:
		if !e.drag.active || e.drag.mode != dragShape || e.drag.page != page {
			return false
		}
		drag := e.drag
		if hasReleaseCoords(ev) {
			if ev.Mods&ui.Shift != 0 {
				pt = snapShapePoint(e.tool, drag.start, pt, e.v.layout.Geometry.Size(page))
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
	case ToolCircle:
		if r.W < 4 || r.H < 4 {
			return
		}
		spec := AnnotationSpec{
			Kind: AnnotationCircle, Rect: r, Color: color,
			FillColor: e.style.FillColor, HasFill: e.style.HasFill,
			StrokeWidth: max(float32(1), e.style.StrokeWidth),
		}
		if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
			e.armPendingCreate(page, id, spec)
		}
	case ToolLine:
		if math.Hypot(float64(drag.current.X-drag.start.X), float64(drag.current.Y-drag.start.Y)) < 4 {
			return
		}
		spec := AnnotationSpec{
			Kind: AnnotationLine, Color: color,
			StrokeWidth: max(float32(1), e.style.StrokeWidth),
			LineStart:   drag.start, LineEnd: drag.current,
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
			StrokeWidth: max(float32(1), e.style.StrokeWidth),
			LineStart:   drag.start, LineEnd: drag.current,
		}
		if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
			e.armPendingCreate(page, id, spec)
		}
	case ToolTextBox:
		rect := e.defaultTextBoxRect(page, r)
		e.tool = ToolSelect
		e.setSelected("", -1)
		e.overlayRev++
		e.v.redraw()
		e.requestHostEdit(EditRequest{Page: page + 1, Kind: AnnotationTextBox, Rect: rect})
	}
}

func cloneAnnotationCopy(a Annotation) Annotation {
	a.Quads = slices.Clone(a.Quads)
	a.Strokes = cloneStrokes(a.Strokes)
	return a
}

func (e *Editor) defaultTextBoxRect(page int, r PageRect) PageRect {
	if r.W < 40 {
		r.W = 180
	}
	if r.H < 24 {
		r.H = 36
	}
	return clampRectToPage(e.v.layout.Geometry.Size(page), r)
}

func (e *Editor) requestHostEdit(req EditRequest) {
	if e.v.closed || e.v.options.OnEditAnnotation == nil {
		return
	}
	e.v.options.OnEditAnnotation(req)
}

func (e *Editor) onImagePointer(page int, ev ui.PointerEvent, bounds ui.Rect) bool {
	if e.pendingImage == nil {
		return false
	}
	pt := e.clampToPage(page, e.v.viewToPagePoint(page, ev.X, ev.Y, bounds))
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return false
		}
		e.drag = editDragState{active: true, mode: dragImage, page: page, start: pt, current: pt}
		e.overlayRev++
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerMove:
		if !e.drag.active || e.drag.mode != dragImage || e.drag.page != page {
			return false
		}
		e.drag.current = pt
		e.drag.preview = e.imageDragRect(page, e.drag.start, pt, ev.Mods&ui.Shift != 0)
		e.overlayRev++
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerRelease:
		if !e.drag.active || e.drag.mode != dragImage || e.drag.page != page {
			return false
		}
		drag := e.drag
		if hasReleaseCoords(ev) {
			drag.current = pt
			drag.preview = e.imageDragRect(page, drag.start, pt, ev.Mods&ui.Shift != 0)
		}
		e.drag = editDragState{}
		e.overlayRev++
		r := drag.preview
		if r.W < 8 || r.H < 8 {
			r = e.defaultImageRect(page, drag.start)
		}
		pending := e.pendingImage
		spec := AnnotationSpec{
			Kind:      AnnotationImage,
			Rect:      r,
			Image:     pending.img,
			ImageData: pending.rawData,
		}
		if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
			e.armPendingCreate(page, id, spec)
			e.setSelected(id, page)
		}
		e.pendingImage = nil
		e.tool = ToolSelect
		e.v.redraw()
		return true
	case ui.PointerCancel:
		return e.cancelActiveDrag()
	}
	return false
}

func (e *Editor) imageDragRect(page int, start, pt PagePoint, preserveRatio bool) PageRect {
	r := rectFromPoints(start, pt)
	if !preserveRatio || e.pendingImage == nil || e.pendingImage.height <= 0 {
		return r
	}
	ratio := float32(e.pendingImage.width) / float32(e.pendingImage.height)
	if r.W/max(float32(1), r.H) > ratio {
		r.W = r.H * ratio
	} else {
		r.H = r.W / ratio
	}
	if pt.X < start.X {
		r.X = start.X - r.W
	} else {
		r.X = start.X
	}
	if pt.Y < start.Y {
		r.Y = start.Y - r.H
	} else {
		r.Y = start.Y
	}
	return clampRectToPage(e.v.layout.Geometry.Size(page), r)
}

func (e *Editor) defaultImageRect(page int, center PagePoint) PageRect {
	sz := e.v.layout.Geometry.Size(page)
	w := float32(180)
	h := float32(120)
	if e.pendingImage != nil && e.pendingImage.width > 0 && e.pendingImage.height > 0 {
		ratio := float32(e.pendingImage.width) / float32(e.pendingImage.height)
		w = min(float32(e.pendingImage.width), max(float32(80), sz.Width*0.35))
		h = w / ratio
		if sz.Height > 0 && h > sz.Height*0.35 {
			h = sz.Height * 0.35
			w = h * ratio
		}
	}
	return clampRectToPage(sz, PageRect{X: center.X - w/2, Y: center.Y - h/2, W: w, H: h})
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
		e.v.repaintPageOverlay(page)
		return true
	case ui.PointerRelease:
		if !e.drag.active || !isCropDrag(e.drag.mode) || e.drag.page != page {
			return false
		}
		if hasReleaseCoords(ev) {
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
			e.v.repaintPageOverlay(page)
			return true
		}
		if rectContains(e.cropBox.rect, pt) {
			e.drag = editDragState{
				active: true, mode: dragCropMove, page: page, start: pt, current: pt,
				origRect: e.cropBox.rect, preview: e.cropBox.rect,
			}
			e.overlayRev++
			e.v.repaintPageOverlay(page)
			return true
		}
	}
	e.cropBox = pendingCropBox{}
	e.drag = editDragState{active: true, mode: dragCropNew, page: page, start: pt, current: pt}
	e.overlayRev++
	e.v.repaintPageOverlay(page)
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
	case ToolInk, ToolRect, ToolCircle, ToolLine, ToolArrow, ToolTextBox, ToolNote, ToolImage:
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
		e.setSelected(hit.ID, page)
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
	return ok && !isTextMarkupKind(a.Kind) && a.Kind != AnnotationImage && a.Kind != AnnotationUnknown
}

func (e *Editor) copySelected(c *ui.Context) bool {
	if e.selected == "" {
		return false
	}
	a, ok := e.findCachedAnnot(e.selected)
	if !ok || isTextMarkupKind(a.Kind) || a.Kind == AnnotationImage || a.Kind == AnnotationUnknown {
		return false
	}
	if c != nil && a.Contents != "" {
		c.WriteClipboard(a.Contents)
	}
	cp := a
	cp.Strokes = cloneStrokes(a.Strokes)
	e.copiedAnnot = &cp
	return true
}

func (e *Editor) pasteCopied() bool {
	if e.copiedAnnot == nil || e.v.document == 0 || len(e.v.pages) == 0 || e.EditingText() {
		return false
	}
	page := e.v.currentPage()
	if page < 0 || page >= len(e.v.pages) {
		return false
	}
	src := *e.copiedAnnot
	spec := duplicatedAnnotSpec(src, e.v.layout.Geometry.Size(page))
	if id, err := e.AddAnnotation(e.v.docContext, page+1, spec); err == nil {
		e.armPendingCreate(page, id, spec)
		e.setSelected(id, page)
		src.Rect = spec.Rect
		src.LineStart, src.LineEnd = spec.LineStart, spec.LineEnd
		src.Strokes = cloneStrokes(spec.Strokes)
		e.copiedAnnot = &src
		e.overlayRev++
		e.v.redraw()
		return true
	}
	return false
}

func (e *Editor) selectCursor(page int, x, y float32, bounds ui.Rect) (s.CursorShape, bool) {
	if bounds.W <= 0 || bounds.H <= 0 {
		return 0, false
	}
	pt := e.v.viewToPagePoint(page, x, y, bounds)
	tol := e.hitTolerance(page, bounds)
	if e.selected != "" {
		if a, ok := e.findCachedAnnot(e.selected); ok && a.Page == page+1 {
			if isLineKind(a.Kind) && hitArrowHandle(a, pt, tol) != handleNone {
				return s.CursorCrosshair, true
			}
			if annotResizable(a.Kind) {
				if h := hitResizeHandle(a.Rect, pt, tol); h != handleNone {
					return handleCursor(h, e.v.rotation), true
				}
			}
		}
	}
	if hit, ok := e.hitAnnotationFilter(page, pt, tol, true); ok {
		if annotMovable(hit.Kind) {
			return s.CursorMove, true
		}
		return 0, false
	}
	return 0, false
}
