package pdf

import (
	"image"
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (e *Editor) armPendingCreate(page int, id AnnotationID, spec AnnotationSpec) {
	if id == "" {
		return
	}
	r := spec.Rect
	if r.W <= 0 || r.H <= 0 {
		if spec.Kind == AnnotationArrow {
			r = arrowBoundingRect(spec.LineStart, spec.LineEnd, spec.StrokeWidth)
		} else if len(spec.Strokes) > 0 {
			r = strokesBoundingRect(spec.Strokes, spec.StrokeWidth)
		}
	}
	e.pendingOverlay = pendingOverlay{
		active:  true,
		page:    page,
		annotID: id,
		annot: Annotation{
			ID: id, Page: page + 1, Kind: spec.Kind, Rect: r,
			Color: spec.Color, FillColor: spec.FillColor, HasFill: spec.HasFill,
			StrokeWidth: spec.StrokeWidth, FontSize: spec.FontSize, FontFamily: spec.FontFamily,
			Contents: spec.Contents, Strokes: cloneStrokes(spec.Strokes),
			LineStart: spec.LineStart, LineEnd: spec.LineEnd,
		},
		targetRev: e.v.pageRevision(page) + 1,
	}
}

func (e *Editor) syncPendingOverlay(page int) {
	if e.pendingOverlay.active && e.pendingOverlay.page == page {
		if frame := e.v.cache[page].frame; frame != nil && frame.key.Revision >= e.pendingOverlay.targetRev {
			e.pendingOverlay = pendingOverlay{}
			e.dragBase = dragBaseFrame{}
		}
	}
}

func (e *Editor) requestDragBase(page int, annotID AnnotationID) {
	cur := e.v.cache[page].frame
	if cur == nil || e.v.document == 0 || annotID == "" {
		return
	}
	e.nextReq++
	reqID, docID, docCtx := e.nextReq, e.v.document, e.v.docContext
	key := cur.key
	key.Tile = image.Rectangle{}
	e.dragBase = dragBaseFrame{doc: docID, page: page, annotID: annotID, reqID: reqID}
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if docCtx.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			pixels, err := eng.RenderWithoutAnnotation(docCtx, doc, key, string(annotID))
			if err != nil || pixels == nil {
				return
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID || e.dragBase.reqID != reqID {
					return false
				}
				if !e.dragBaseNeeded(page, annotID) {
					e.dragBase = dragBaseFrame{}
					return false
				}
				// Release the raw RGBA buffer immediately after uploading the GPU bitmap.
				e.dragBase.frame = &pageFrame{key: key, bitmap: ui.NewBitmap(pixels)}
				e.overlayRev++
				e.v.redraw()
				return true
			})
		},
	})
}

func (e *Editor) dragBaseNeeded(page int, annotID AnnotationID) bool {
	if e.drag.active && e.drag.page == page && e.drag.annotID == annotID {
		return true
	}
	if e.pendingOverlay.active && e.pendingOverlay.page == page && e.pendingOverlay.annotID == annotID {
		return true
	}
	return e.inlineEdit.active && !e.inlineEdit.isNote && e.inlineEdit.page == page && e.inlineEdit.annotID == annotID
}

func (e *Editor) dragBaseForPage(doc uint64, page int) *pageFrame {
	e.syncPendingOverlay(page)
	if e.dragBase.frame == nil || e.dragBase.doc != doc || e.dragBase.page != page {
		return nil
	}
	if !e.dragBaseNeeded(page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
		return nil
	}
	return e.dragBase.frame
}

func (e *Editor) paintPageOverlay(p *ui.Painter, page int, bounds ui.Rect) {
	e.syncPendingOverlay(page)
	if e.inlineEdit.active && e.inlineEdit.isNote && e.inlineEdit.page == page && e.inlineEdit.annotID == "" {
		e.paintNoteIcon(p, e.v.pageToViewRect(page, e.inlineEdit.rect, bounds), e.inlineEdit.color, e.pageScale(page, bounds))
	}
	if e.pendingOverlay.active && e.pendingOverlay.page == page {
		e.paintAnnotLivePreview(p, page, e.pendingOverlay.annot, bounds)
	}
	if e.selected != "" {
		if a, ok := e.findCachedAnnot(e.selected); ok && a.Page == page+1 {
			e.paintSelectedOverlay(p, page, a, bounds)
		}
	}
	if e.hoverNote != "" && e.hoverNotePage == page && !e.inlineEdit.active && !e.drag.active {
		if a, ok := e.findCachedAnnot(e.hoverNote); ok && a.Page == page+1 && a.Kind == AnnotationNote && a.Contents != "" {
			e.paintNoteHoverCard(p, page, a, bounds)
		}
	}
	if e.cropBox.active && e.cropBox.page == page && (!e.drag.active || !isCropDrag(e.drag.mode)) {
		e.paintCropBox(p, page, e.cropBox.rect, bounds, true)
	}
	if !e.drag.active || e.drag.page != page {
		return
	}
	switch e.drag.mode {
	case dragInk:
		e.paintInkPreview(p, page, bounds)
	case dragShape:
		e.paintShapePreview(p, page, bounds)
	case dragCropNew, dragCropMove, dragCropResize:
		e.paintCropBox(p, page, e.drag.preview, bounds, e.drag.mode != dragCropNew)
	}
}

func (e *Editor) paintSelectedOverlay(p *ui.Painter, page int, a Annotation, bounds ui.Rect) {
	live, shown := e.liveSelectedAnnotation(page, a)
	if live && (!e.pendingOverlay.active || e.pendingOverlay.annotID != a.ID) {
		e.paintAnnotLivePreview(p, page, shown, bounds)
	}
	if e.inlineEdit.active && !e.inlineEdit.isNote && e.inlineEdit.annotID == a.ID {
		return
	}
	if shown.Kind == AnnotationArrow {
		e.paintArrowHandles(p, page, shown.LineStart, shown.LineEnd, bounds)
		return
	}
	if isTextMarkupKind(shown.Kind) && len(shown.Quads) > 0 {
		e.paintQuadSelection(p, page, shown.Quads, bounds)
		return
	}
	e.paintSelectionBox(p, page, shown.Rect, bounds, annotResizable(shown.Kind))
}

func (e *Editor) liveSelectedAnnotation(page int, a Annotation) (bool, Annotation) {
	if e.drag.active && e.drag.page == page && e.drag.annotID == a.ID {
		switch e.drag.mode {
		case dragMoveAnnot:
			if !e.drag.moved {
				return false, a
			}
			return true, shiftedAnnotation(a, e.drag.preview, e.drag.origRect, e.drag.origStart, e.drag.origEnd, e.drag.origStrokes)
		case dragResizeAnnot:
			a.Rect = e.drag.preview
			return true, a
		case dragArrowEnd:
			a.LineStart, a.LineEnd = e.drag.previewStart, e.drag.previewEnd
			a.Rect = arrowBoundingRect(a.LineStart, a.LineEnd, a.StrokeWidth)
			return true, a
		}
	}
	if e.pendingOverlay.active && e.pendingOverlay.page == page && e.pendingOverlay.annotID == a.ID {
		return true, e.pendingOverlay.annot
	}
	return false, a
}

func shiftedAnnotation(a Annotation, preview, origRect PageRect, origStart, origEnd PagePoint, origStrokes [][]PagePoint) Annotation {
	dx, dy := preview.X-origRect.X, preview.Y-origRect.Y
	a.Rect = preview
	if a.Kind == AnnotationArrow {
		a.LineStart = PagePoint{X: origStart.X + dx, Y: origStart.Y + dy}
		a.LineEnd = PagePoint{X: origEnd.X + dx, Y: origEnd.Y + dy}
	}
	if a.Kind == AnnotationInk && len(origStrokes) > 0 {
		a.Strokes = translateStrokes(origStrokes, dx, dy)
	}
	return a
}

func (e *Editor) paintAnnotLivePreview(p *ui.Painter, page int, a Annotation, bounds ui.Rect) {
	scale := e.pageScale(page, bounds)
	color := a.Color
	if color.A == 0 {
		color = e.effectiveColor(ToolRect)
	}
	stroke := rgbaToStyleColor(color)
	vr := e.v.pageToViewRect(page, a.Rect, bounds)

	switch a.Kind {
	case AnnotationRect:
		if a.HasFill && a.FillColor.A > 0 {
			p.Fill(vr, rgbaToStyleColor(a.FillColor), 0)
		}
		p.Border(vr, stroke, max(1.5, max(float32(1), a.StrokeWidth)*scale), 0)
	case AnnotationArrow:
		x0, y0 := e.v.pageToViewPoint(page, a.LineStart, bounds)
		x1, y1 := e.v.pageToViewPoint(page, a.LineEnd, bounds)
		paintArrowVector(p, x0, y0, x1, y1, max(float32(1.5), a.StrokeWidth), scale, stroke)
	case AnnotationTextBox:
		e.paintTextBoxPreview(p, vr, a, scale, stroke)
	case AnnotationNote:
		e.paintNoteIcon(p, vr, color, scale)
	case AnnotationInk:
		e.paintInkStrokes(p, page, a.Strokes, a.StrokeWidth, stroke, bounds)
	}
}

func (e *Editor) paintRotatedRect(p *ui.Painter, vr ui.Rect, fn func(local ui.Rect)) {
	rot := e.v.rotation & 3
	if rot == 0 {
		fn(vr)
		return
	}
	w, h := vr.W, vr.H
	if rot%2 != 0 {
		w, h = h, w
	}
	dst := ui.Rect{X: vr.X + (vr.W-w)/2, Y: vr.Y + (vr.H-h)/2, W: w, H: h}
	p.Transform(ui.Rotation(float32(rot*90)).Around(vr.X+vr.W/2, vr.Y+vr.H/2), func() {
		fn(dst)
	})
}

func (e *Editor) paintNoteIcon(p *ui.Painter, vr ui.Rect, color RGBA, scale float32) {
	e.paintRotatedRect(p, vr, func(r ui.Rect) {
		p.Fill(r, rgbaToStyleColor(color), 4)
		p.Border(r, s.Palette.Border, max(1, scale), 4)
		for i := range 3 {
			ly := r.Y + r.H*0.28 + float32(i)*(r.H*0.2)
			p.Fill(ui.Rect{X: r.X + r.W*0.2, Y: ly, W: r.W * 0.6, H: max(1, scale)}, s.Palette.TextMuted, 0)
		}
	})
}

func (e *Editor) paintTextBoxPreview(p *ui.Painter, vr ui.Rect, a Annotation, scale float32, textColor s.Color) {
	e.paintRotatedRect(p, vr, func(r ui.Rect) {
		if a.HasFill && a.FillColor.A > 0 {
			p.Fill(r, rgbaToStyleColor(a.FillColor), 0)
		}
		if a.Contents == "" {
			return
		}
		fontPx := max(float32(8), max(float32(12), a.FontSize)*scale)
		pad := max(float32(2), 4*scale)
		p.Clip(r, 0, func() {
			layout := p.ShapeText(a.Contents, s.FontSize(fontPx), max(float32(20), r.W-2*pad))
			p.Text(layout, r.X+pad, r.Y+pad, textColor)
		})
	})
}

func (e *Editor) paintInkStrokes(p *ui.Painter, page int, strokes [][]PagePoint, strokeWidth float32, color s.Color, bounds ui.Rect) {
	w := max(float32(1.5), max(float32(1), strokeWidth)*e.pageScale(page, bounds))
	for _, st := range strokes {
		if len(st) < 2 {
			continue
		}
		pts := make([][2]float32, len(st))
		for i, pt := range st {
			pts[i][0], pts[i][1] = e.v.pageToViewPoint(page, pt, bounds)
		}
		p.StrokePolyline(pts, w, color)
	}
}

func (e *Editor) paintSelectionBox(p *ui.Painter, page int, r PageRect, bounds ui.Rect, withHandles bool) {
	vr := e.v.pageToViewRect(page, r, bounds)
	outset := ui.Rect{X: vr.X - 2, Y: vr.Y - 2, W: vr.W + 4, H: vr.H + 4}
	p.Border(outset, s.Palette.Accent, 1.5, 2)
	if !withHandles {
		return
	}
	paintRectHandles(p, e, page, r, bounds)
}

func (e *Editor) paintQuadSelection(p *ui.Painter, page int, quads []PageQuad, bounds ui.Rect) {
	for _, q := range quads {
		minX, minY := q[0].X, q[0].Y
		maxX, maxY := minX, minY
		for _, pt := range q[1:] {
			minX, minY = min(minX, pt.X), min(minY, pt.Y)
			maxX, maxY = max(maxX, pt.X), max(maxY, pt.Y)
		}
		vr := e.v.pageToViewRect(page, PageRect{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, bounds)
		outset := ui.Rect{X: vr.X - 2, Y: vr.Y - 1, W: vr.W + 4, H: vr.H + 2}
		p.Border(outset, s.Palette.Accent, 1.5, 2)
	}
}

func paintRectHandles(p *ui.Painter, e *Editor, page int, r PageRect, bounds ui.Rect) {
	const radius = 4.0
	accent := s.Palette.Accent
	fill := s.Palette.Surface
	for _, hp := range handlePositions(r) {
		hx, hy := e.v.pageToViewPoint(page, hp, bounds)
		hr := ui.Rect{X: hx - radius, Y: hy - radius, W: 2 * radius, H: 2 * radius}
		p.Fill(hr, fill, radius)
		p.Border(hr, accent, 1.5, radius)
	}
}

func (e *Editor) paintNoteHoverCard(p *ui.Painter, page int, a Annotation, bounds ui.Rect) {
	anchor := e.v.pageToViewRect(page, a.Rect, bounds)
	const pad, maxW, maxH = float32(8), float32(200), float32(72)
	layout := p.ShapeText(a.Contents, s.FontSize(12), maxW-2*pad)
	cardW := min(maxW, max(float32(80), layout.Width+2*pad))
	cardH := min(maxH, max(float32(28), layout.Height+2*pad))
	x := anchor.X + anchor.W + 6
	if x+cardW > bounds.X+bounds.W-4 {
		x = max(bounds.X+4, anchor.X-cardW-6)
	}
	y := max(bounds.Y+4, min(anchor.Y, bounds.Y+bounds.H-cardH-4))
	card := ui.Rect{X: x, Y: y, W: cardW, H: cardH}
	p.Fill(card, s.Palette.Surface, 6)
	p.Border(card, s.Palette.Border, 1, 6)
	p.Clip(ui.Rect{X: card.X + pad, Y: card.Y + pad, W: card.W - 2*pad, H: card.H - 2*pad}, 0, func() {
		p.Text(layout, card.X+pad, card.Y+pad, s.Palette.Text)
	})
}

func (e *Editor) paintArrowHandles(p *ui.Painter, page int, start, end PagePoint, bounds ui.Rect) {
	const r = 4.5
	accent := s.Palette.Accent
	fill := s.Palette.Surface
	for _, pt := range [2]PagePoint{start, end} {
		hx, hy := e.v.pageToViewPoint(page, pt, bounds)
		hr := ui.Rect{X: hx - r, Y: hy - r, W: 2 * r, H: 2 * r}
		p.Fill(hr, fill, r)
		p.Border(hr, accent, 1.5, r)
	}
}

func (e *Editor) paintInkPreview(p *ui.Painter, page int, bounds ui.Rect) {
	if len(e.drag.points) < 2 {
		return
	}
	e.paintInkStrokes(p, page, [][]PagePoint{e.drag.points}, e.style.StrokeWidth, rgbaToStyleColor(e.effectiveColor(ToolInk)), bounds)
}

func (e *Editor) paintShapePreview(p *ui.Painter, page int, bounds ui.Rect) {
	stroke := rgbaToStyleColor(e.effectiveColor(e.tool))
	scale := e.pageScale(page, bounds)
	switch e.tool {
	case ToolRect, ToolTextBox:
		vr := e.v.pageToViewRect(page, e.drag.preview, bounds)
		if e.style.HasFill && e.style.FillColor.A > 0 {
			p.Fill(vr, rgbaToStyleColor(e.style.FillColor), 0)
		}
		p.Border(vr, stroke, max(1.5, e.style.StrokeWidth*scale), 0)
	case ToolArrow:
		x0, y0 := e.v.pageToViewPoint(page, e.drag.start, bounds)
		x1, y1 := e.v.pageToViewPoint(page, e.drag.current, bounds)
		paintArrowVector(p, x0, y0, x1, y1, max(float32(1.5), e.style.StrokeWidth), scale, stroke)
	}
}

func paintArrowVector(p *ui.Painter, x0, y0, x1, y1, strokeWidth, scale float32, color s.Color) {
	w := max(float32(1.5), strokeWidth*scale)
	var path ui.Path
	path.MoveTo(x0, y0).LineTo(x1, y1)
	dx, dy := float64(x1-x0), float64(y1-y0)
	if length := math.Hypot(dx, dy); length > 1 {
		angle := math.Atan2(dy, dx)
		head := max(float64(8*scale), float64(w)*4.0)
		spread := 28.0 * math.Pi / 180.0
		path.MoveTo(x1-float32(head*math.Cos(angle-spread)), y1-float32(head*math.Sin(angle-spread))).
			LineTo(x1, y1).
			LineTo(x1-float32(head*math.Cos(angle+spread)), y1-float32(head*math.Sin(angle+spread)))
	}
	p.StrokePath(&path, w, color)
}

func (e *Editor) paintCropBox(p *ui.Painter, page int, rect PageRect, bounds ui.Rect, withHandles bool) {
	vr := e.v.pageToViewRect(page, rect, bounds)
	shade := s.RGBA(0, 0, 0, 0.38)
	p.Fill(ui.Rect{X: bounds.X, Y: bounds.Y, W: bounds.W, H: max(0, vr.Y-bounds.Y)}, shade, 0)
	p.Fill(ui.Rect{X: bounds.X, Y: vr.Y + vr.H, W: bounds.W, H: max(0, bounds.Y+bounds.H-(vr.Y+vr.H))}, shade, 0)
	p.Fill(ui.Rect{X: bounds.X, Y: vr.Y, W: max(0, vr.X-bounds.X), H: vr.H}, shade, 0)
	p.Fill(ui.Rect{X: vr.X + vr.W, Y: vr.Y, W: max(0, bounds.X+bounds.W-(vr.X+vr.W)), H: vr.H}, shade, 0)
	p.Border(vr, s.Palette.Accent, 2, 0)
	if withHandles {
		paintRectHandles(p, e, page, rect, bounds)
	}
}
