package pdf

import (
	"math"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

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
	sz := e.v.layout.Geometry.Size(page)
	switch e.drag.mode {
	case dragCropNew:
		e.drag.preview = rectFromPoints(e.drag.start, pt)
	case dragCropMove:
		dx, dy := pt.X-e.drag.start.X, pt.Y-e.drag.start.Y
		e.drag.preview = clampRectToPage(sz, PageRect{
			X: e.drag.origRect.X + dx, Y: e.drag.origRect.Y + dy,
			W: e.drag.origRect.W, H: e.drag.origRect.H,
		})
	case dragCropResize:
		e.drag.preview = clampRectToPage(sz, applyResizeHandle(e.drag.origRect, e.drag.handle, pt))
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
	a, ok := e.findAnnotOrPending(e.selected)
	return ok && !isTextMarkupKind(a.Kind) && a.Kind != AnnotationImage && a.Kind != AnnotationUnknown
}

func (e *Editor) copySelected(c *ui.Context) bool {
	if e.selected == "" {
		return false
	}
	a, ok := e.findAnnotOrPending(e.selected)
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
		if a, ok := e.findAnnotOrPending(e.selected); ok && a.Page == page+1 {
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
