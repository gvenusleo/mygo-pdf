package pdf

import (
	"fmt"
	"image"
	"math"
	"slices"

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
			if a, ok := e.findAnnotOrPending(e.selected); ok && a.Page > 0 && (a.Kind == AnnotationTextBox || a.Kind == AnnotationNote) {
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
	a, ok := e.findAnnotOrPending(e.selected)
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
			e.dispatchFormPointer(page, e.formFocusedPage, 2, pt, ev.Mods)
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
		prevFormPage := e.formFocusedPage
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
		e.dispatchFormPointer(page, prevFormPage, 1, pt, ev.Mods)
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
	a, ok := e.findAnnotOrPending(e.selected)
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
		e.dispatchFormPointer(page, e.formFocusedPage, 0, pt, ev.Mods)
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
		e.dispatchFormPointer(page, e.formFocusedPage, 2, pt, ev.Mods)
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
		if a, ok := e.findAnnotOrPending(drag.annotID); ok {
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
	a, ok := e.findAnnotOrPending(drag.annotID)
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
