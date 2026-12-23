package pdf

import (
	"image"
	"math"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func (e *Editor) addPendingOverlay(ov pendingOverlay) {
	if ov.annotID == "" {
		return
	}
	if i := slices.IndexFunc(e.pendingOverlays, func(p pendingOverlay) bool {
		return p.page == ov.page && p.annotID == ov.annotID
	}); i >= 0 {
		e.pendingOverlays[i] = ov
		return
	}
	e.pendingOverlays = append(e.pendingOverlays, ov)
}

func (e *Editor) removePendingOverlay(page int, id AnnotationID) {
	e.pendingOverlays = slices.DeleteFunc(e.pendingOverlays, func(p pendingOverlay) bool {
		return p.page == page && p.annotID == id
	})
	if !e.hasPendingOverlayOnPage(page) {
		delete(e.pendingTargetRev, page)
	}
}

func (e *Editor) hasPendingOverlayOnPage(page int) bool {
	for _, p := range e.pendingOverlays {
		if p.page == page {
			return true
		}
	}
	return false
}

func (e *Editor) findPendingOverlay(page int, id AnnotationID) (pendingOverlay, bool) {
	for _, p := range e.pendingOverlays {
		if p.page == page && p.annotID == id {
			return p, true
		}
	}
	return pendingOverlay{}, false
}

func (e *Editor) armPendingCreate(page int, id AnnotationID, spec AnnotationSpec) {
	if id == "" {
		return
	}
	r := spec.Rect
	if r.W <= 0 || r.H <= 0 {
		if spec.Kind == AnnotationArrow || spec.Kind == AnnotationLine {
			r = lineBoundingRect(spec.LineStart, spec.LineEnd, spec.StrokeWidth, spec.Kind == AnnotationArrow)
		} else if len(spec.Strokes) > 0 {
			r = strokesBoundingRect(spec.Strokes, spec.StrokeWidth)
		}
	}
	var imgBmp *ui.Bitmap
	if spec.Kind == AnnotationImage {
		if e.pendingImage != nil && e.pendingImage.bitmap != nil {
			imgBmp = e.pendingImage.bitmap
		} else if spec.Image != nil {
			imgBmp = ui.NewBitmap(spec.Image)
		}
	}
	e.addPendingOverlay(pendingOverlay{
		page:    page,
		annotID: id,
		bitmap:  imgBmp,
		annot: Annotation{
			ID: id, Page: page + 1, Kind: spec.Kind, Rect: r,
			Color: spec.Color, FillColor: spec.FillColor, HasFill: spec.HasFill,
			StrokeWidth: spec.StrokeWidth, FontSize: spec.FontSize, FontFamily: spec.FontFamily,
			Contents: spec.Contents, Quads: slices.Clone(spec.Quads),
			Strokes: cloneStrokes(spec.Strokes), LineStart: spec.LineStart, LineEnd: spec.LineEnd,
			Editable: true,
		},
		targetRev: e.bumpPendingTargetRev(page),
	})
}

func (e *Editor) syncPendingOverlays(page int) {
	if len(e.pendingOverlays) == 0 {
		return
	}
	// Determine the highest revision actually displayed on screen for this page.
	// In tile mode, wait until the new-revision tiles cover the viewport so a
	// low-resolution fallback frame never clears pending overlays prematurely.
	full := e.v.pageRasterKey(e.v.layout, page, render.FullPageResolution(e.v.scale))
	inTileMode := e.v.currentDemand.tileAll || e.v.needsTiles(page, full)
	var readyRev uint64
	if inTileMode {
		if keys := e.v.tileKeysForPage(page); len(keys) > 0 && e.v.tilesCoverViewport(page, e.v.layout.page(page)) {
			readyRev = keys[0].Revision
		}
	} else if frame := e.v.cache[page].frame; frame != nil {
		readyRev = frame.key.Revision
	}
	if readyRev == 0 {
		return
	}
	removedDrag := false
	e.pendingOverlays = slices.DeleteFunc(e.pendingOverlays, func(ov pendingOverlay) bool {
		if ov.page != page || readyRev < ov.targetRev {
			return false
		}
		if e.dragBase.page == page && e.dragBase.annotID == ov.annotID {
			removedDrag = true
		}
		return true
	})
	if !e.hasPendingOverlayOnPage(page) {
		delete(e.pendingTargetRev, page)
	}
	if removedDrag && !e.dragBaseNeeded(page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
	}
}

func (e *Editor) requestDragBase(page int, annotID AnnotationID, wantSprite bool) {
	if e.v.document == 0 || annotID == "" {
		return
	}
	e.nextReq++
	reqID, docID, docCtx := e.nextReq, e.v.document, e.v.docContext
	fullSize := e.dragBaseFullSize(page)
	if fullSize.X <= 0 || fullSize.Y <= 0 {
		return
	}
	origRect, region := e.dragBaseRegion(page, annotID, fullSize)
	if region.Empty() {
		return
	}
	rot := e.v.rotation
	pageRev := e.v.pageRevision(page)
	key := rasterKey{
		Document: docID,
		Page:     page,
		Size:     fullSize,
		Rotation: rot,
		Tile:     region,
	}
	e.dragBase = dragBaseFrame{
		doc:      docID,
		page:     page,
		pageRev:  pageRev,
		annotID:  annotID,
		reqID:    reqID,
		rotation: rot,
		origRect: origRect,
		fullSize: fullSize,
		region:   region,
	}
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if docCtx.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			layers, err := eng.RenderAnnotDragLayers(docCtx, doc, key, string(annotID), wantSprite)
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID || e.dragBase.reqID != reqID {
					return false
				}
				if err != nil || layers.Under == nil || !e.dragBaseNeeded(page, annotID) {
					e.dragBase = dragBaseFrame{}
					e.overlayRev++
					e.v.repaintPageOverlay(page)
					return true
				}
				e.dragBase.under = ui.NewBitmap(layers.Under)
				if layers.Sprite != nil {
					e.dragBase.sprite = ui.NewBitmap(layers.Sprite)
				}
				e.overlayRev++
				e.v.repaintPageOverlay(page)
				return true
			})
		},
	})
}

func (e *Editor) dragBaseFullSize(page int) image.Point {
	if tileKeys := e.v.tileKeysForPage(page); len(tileKeys) > 0 && tileKeys[0].Rotation == e.v.rotation {
		return tileKeys[0].Size
	}
	if cur := e.v.cache[page].frame; cur != nil && cur.key.Rotation == e.v.rotation && cur.key.Size.X > 0 && cur.key.Size.Y > 0 {
		return cur.key.Size
	}
	return e.v.pageRasterKey(e.v.layout, page, render.FullPageResolution(e.v.scale)).Size
}

func (e *Editor) dragBaseRegion(page int, annotID AnnotationID, fullSize image.Point) (PageRect, image.Rectangle) {
	full := image.Rect(0, 0, fullSize.X, fullSize.Y)
	a, ok := e.findCachedAnnot(annotID)
	if !ok {
		return PageRect{}, full
	}
	vr := e.v.pageToViewRect(page, a.Rect, ui.Rect{W: float32(fullSize.X), H: float32(fullSize.Y)})
	pad := max(float32(12), a.StrokeWidth*4*float32(e.v.scale))
	box := image.Rect(
		int(math.Floor(float64(vr.X-pad))),
		int(math.Floor(float64(vr.Y-pad))),
		int(math.Ceil(float64(vr.X+vr.W+pad))),
		int(math.Ceil(float64(vr.Y+vr.H+pad))),
	).Intersect(full)
	if box.Empty() {
		return a.Rect, full
	}
	return a.Rect, box
}

func (e *Editor) dragBaseNeeded(page int, annotID AnnotationID) bool {
	if e.drag.active && e.drag.page == page && e.drag.annotID == annotID {
		return true
	}
	if _, ok := e.findPendingOverlay(page, annotID); ok {
		return true
	}
	return e.hiddenAnnot != "" && e.hiddenAnnot == annotID
}

func (e *Editor) dragBaseForPage(doc uint64, page int) *dragBaseFrame {
	e.syncPendingOverlays(page)
	return e.dragBaseForPageSynced(doc, page)
}

func (e *Editor) dragBaseForPageSynced(doc uint64, page int) *dragBaseFrame {
	if !e.dragBase.ready() || e.dragBase.doc != doc || e.dragBase.page != page || e.dragBase.rotation != e.v.rotation {
		return nil
	}
	if !e.dragBaseNeeded(page, e.dragBase.annotID) {
		e.dragBase = dragBaseFrame{}
		return nil
	}
	return &e.dragBase
}

func (e *Editor) hasActiveDragBase(page int, annotID AnnotationID, needSprite bool) bool {
	if e.dragBase.doc != e.v.document || e.dragBase.page != page ||
		e.dragBase.pageRev != e.v.pageRevision(page) ||
		e.dragBase.annotID != annotID || e.dragBase.reqID == 0 ||
		e.dragBase.rotation != e.v.rotation {
		return false
	}
	if e.dragBase.ready() && needSprite && e.dragBase.sprite == nil {
		return false
	}
	return true
}

func (e *Editor) dragBaseInFlight(page int, annotID AnnotationID) bool {
	return e.dragBase.doc == e.v.document && e.dragBase.page == page &&
		e.dragBase.annotID == annotID && e.dragBase.reqID != 0 && !e.dragBase.ready()
}

func (e *Editor) paintDragSprite(p *ui.Painter, page int, annotID AnnotationID, curRect PageRect, bounds ui.Rect) bool {
	base := e.dragBaseForPageSynced(e.v.document, page)
	if base == nil || base.sprite == nil || base.annotID != annotID {
		return false
	}
	dst := regionDstRect(bounds, base.fullSize, base.region)
	ox, oy := e.v.pageToViewPoint(page, PagePoint{X: base.origRect.X, Y: base.origRect.Y}, bounds)
	nx, ny := e.v.pageToViewPoint(page, PagePoint{X: curRect.X, Y: curRect.Y}, bounds)
	dst.X += nx - ox
	dst.Y += ny - oy
	p.Image(base.sprite, dst, ui.FillBox)
	return true
}

func (e *Editor) paintDragSpriteScaled(p *ui.Painter, page int, annotID AnnotationID, curRect PageRect, bounds ui.Rect) bool {
	base := e.dragBaseForPageSynced(e.v.document, page)
	if base == nil || base.sprite == nil || base.annotID != annotID {
		return false
	}
	origVR := e.v.pageToViewRect(page, base.origRect, bounds)
	curVR := e.v.pageToViewRect(page, curRect, bounds)
	if origVR.W <= 0 || origVR.H <= 0 || curVR.W <= 0 || curVR.H <= 0 {
		return false
	}
	regionDst := regionDstRect(bounds, base.fullSize, base.region)
	sx, sy := curVR.W/origVR.W, curVR.H/origVR.H
	dst := ui.Rect{
		X: curVR.X + (regionDst.X-origVR.X)*sx,
		Y: curVR.Y + (regionDst.Y-origVR.Y)*sy,
		W: regionDst.W * sx,
		H: regionDst.H * sy,
	}
	p.Clip(curVR, 0, func() {
		p.Image(base.sprite, dst, ui.FillBox)
	})
	return true
}

func (e *Editor) paintPageOverlay(p *ui.Painter, page int, bounds ui.Rect) {
	e.syncPendingOverlays(page)
	for _, ov := range e.pendingOverlays {
		if ov.page == page {
			if e.hiddenAnnot != "" && ov.annotID == e.hiddenAnnot {
				continue
			}
			if (ov.isMove || (ov.annot.Kind == AnnotationImage && ov.bitmap == nil)) && e.dragBaseInFlight(page, ov.annotID) {
				continue
			}
			if ov.isMove && e.paintDragSprite(p, page, ov.annotID, ov.annot.Rect, bounds) {
				continue
			}
			if !ov.isMove && ov.annot.Kind == AnnotationImage && ov.bitmap == nil &&
				e.paintDragSpriteScaled(p, page, ov.annotID, ov.annot.Rect, bounds) {
				continue
			}
			e.paintAnnotLivePreview(p, page, ov.annot, ov.bitmap, bounds)
		}
	}
	if e.selected != "" {
		if a, ok := e.findCachedAnnot(e.selected); ok && a.Page == page+1 {
			e.paintSelectedOverlay(p, page, a, bounds)
		} else if ov, ok := e.findPendingOverlay(page, e.selected); ok {
			e.paintSelectedOverlay(p, page, ov.annot, bounds)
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
	case dragImage:
		e.paintImageDragPreview(p, page, bounds)
	case dragCropNew, dragCropMove, dragCropResize:
		e.paintCropBox(p, page, e.drag.preview, bounds, e.drag.mode != dragCropNew)
	}
}

func (e *Editor) paintSelectedOverlay(p *ui.Painter, page int, a Annotation, bounds ui.Rect) {
	if e.hiddenAnnot != "" && e.hiddenAnnot == a.ID {
		return
	}
	live, shown := e.liveSelectedAnnotation(page, a)
	if _, pending := e.findPendingOverlay(page, a.ID); live && !pending && !e.dragBaseInFlight(page, a.ID) {
		isMove := e.drag.active && e.drag.mode == dragMoveAnnot && e.drag.annotID == a.ID
		if isMove && e.paintDragSprite(p, page, a.ID, shown.Rect, bounds) {
			// Painted exact PDFium drag sprite.
		} else if !isMove && shown.Kind == AnnotationImage && e.paintDragSpriteScaled(p, page, a.ID, shown.Rect, bounds) {
			// Painted scaled PDFium image sprite.
		} else {
			e.paintAnnotLivePreview(p, page, shown, nil, bounds)
		}
	}
	if isLineKind(shown.Kind) {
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
			a.Rect = lineBoundingRect(a.LineStart, a.LineEnd, a.StrokeWidth, a.Kind == AnnotationArrow)
			return true, a
		}
	}
	if ov, ok := e.findPendingOverlay(page, a.ID); ok {
		return true, ov.annot
	}
	return false, a
}

func shiftedAnnotation(a Annotation, preview, origRect PageRect, origStart, origEnd PagePoint, origStrokes [][]PagePoint) Annotation {
	dx, dy := preview.X-origRect.X, preview.Y-origRect.Y
	a.Rect = preview
	if isLineKind(a.Kind) {
		a.LineStart = PagePoint{X: origStart.X + dx, Y: origStart.Y + dy}
		a.LineEnd = PagePoint{X: origEnd.X + dx, Y: origEnd.Y + dy}
	}
	if a.Kind == AnnotationInk && len(origStrokes) > 0 {
		a.Strokes = translateStrokes(origStrokes, dx, dy)
	}
	return a
}

func (e *Editor) paintAnnotLivePreview(p *ui.Painter, page int, a Annotation, bmp *ui.Bitmap, bounds ui.Rect) {
	scale := e.pageScale(page, bounds)
	color := a.Color
	if color.A == 0 {
		color = e.effectiveColor(ToolRect)
	}
	stroke := rgbaToStyleColor(color)
	vr := e.v.pageToViewRect(page, a.Rect, bounds)

	switch a.Kind {
	case AnnotationHighlight, AnnotationUnderline, AnnotationStrikeout:
		e.paintMarkupLivePreview(p, page, a, scale, bounds)
	case AnnotationRect:
		paintRectVector(p, vr, a.Color, a.FillColor, a.HasFill, a.StrokeWidth, scale)
	case AnnotationCircle:
		paintEllipseVector(p, vr, a.Color, a.FillColor, a.HasFill, a.StrokeWidth, scale)
	case AnnotationLine:
		x0, y0 := e.v.pageToViewPoint(page, a.LineStart, bounds)
		x1, y1 := e.v.pageToViewPoint(page, a.LineEnd, bounds)
		paintLineVector(p, x0, y0, x1, y1, a.StrokeWidth, scale, stroke)
	case AnnotationArrow:
		x0, y0 := e.v.pageToViewPoint(page, a.LineStart, bounds)
		x1, y1 := e.v.pageToViewPoint(page, a.LineEnd, bounds)
		paintArrowVector(p, x0, y0, x1, y1, a.StrokeWidth, scale, stroke)
	case AnnotationTextBox:
		e.paintTextBoxPreview(p, vr, a, scale, stroke)
	case AnnotationNote:
		e.paintNoteIcon(p, vr, color, scale)
	case AnnotationInk:
		e.paintInkStrokes(p, page, a.Strokes, a.StrokeWidth, stroke, bounds)
	case AnnotationImage:
		if bmp != nil {
			e.paintRotatedRect(p, vr, func(r ui.Rect) {
				p.Image(bmp, r, ui.FillBox)
			})
		} else {
			p.Fill(vr, s.RGBA(37, 99, 235, 0.08), 0)
			p.StrokeDashed(vr, s.Palette.Accent, 0, 1.5)
		}
	}
}

func (e *Editor) paintMarkupLivePreview(p *ui.Painter, page int, a Annotation, scale float32, bounds ui.Rect) {
	if len(a.Quads) == 0 {
		return
	}
	c := a.Color
	if c.A == 0 {
		switch a.Kind {
		case AnnotationHighlight:
			c = e.effectiveColor(ToolHighlight)
		case AnnotationUnderline:
			c = e.effectiveColor(ToolUnderline)
		case AnnotationStrikeout:
			c = e.effectiveColor(ToolStrikeout)
		}
	}
	sc := rgbaToStyleColor(c)
	lw := scale
	for _, q := range a.Quads {
		switch a.Kind {
		case AnnotationHighlight:
			vr := e.v.pageToViewRect(page, quadBounds(q), bounds)
			p.Fill(vr, sc, 0)
		case AnnotationUnderline:
			// PDFium's built-in Underline AP draws a 1pt stroke inset 1pt upward from
			// the quad's bottom edge (q[2]..q[3] toward q[0]..q[1]).
			p0 := insetAlongQuad(q[2], q[0], 1)
			p1 := insetAlongQuad(q[3], q[1], 1)
			x0, y0 := e.v.pageToViewPoint(page, p0, bounds)
			x1, y1 := e.v.pageToViewPoint(page, p1, bounds)
			var path ui.Path
			path.Cap(ui.ButtCap).MoveTo(x0, y0).LineTo(x1, y1)
			p.StrokePath(&path, lw, sc)
		case AnnotationStrikeout:
			m0 := PagePoint{X: (q[0].X + q[2].X) / 2, Y: (q[0].Y + q[2].Y) / 2}
			m1 := PagePoint{X: (q[1].X + q[3].X) / 2, Y: (q[1].Y + q[3].Y) / 2}
			x0, y0 := e.v.pageToViewPoint(page, m0, bounds)
			x1, y1 := e.v.pageToViewPoint(page, m1, bounds)
			var path ui.Path
			path.Cap(ui.ButtCap).MoveTo(x0, y0).LineTo(x1, y1)
			p.StrokePath(&path, lw, sc)
		}
	}
}

func insetAlongQuad(from, toward PagePoint, dist float32) PagePoint {
	dx, dy := toward.X-from.X, toward.Y-from.Y
	length := float32(math.Hypot(float64(dx), float64(dy)))
	if length <= 1e-3 {
		return from
	}
	step := min(dist, length/2)
	return PagePoint{X: from.X + dx*(step/length), Y: from.Y + dy*(step/length)}
}

// paintRectVector mirrors PDFium's applyRectStampAppearance geometry (inset by
// strokePx/2 when stroked, full rect when fill-only) so preview matches commit 1:1.
func paintRectVector(p *ui.Painter, vr ui.Rect, strokeColor, fillColor RGBA, hasFill bool, strokeWidth, scale float32) {
	if vr.W <= 0 || vr.H <= 0 {
		return
	}
	lw := max(float32(1), strokeWidth)
	strokePx := lw * scale
	hasStroke := strokeColor.A > 0
	inset := float32(0)
	if hasStroke {
		inset = strokePx / 2
	}
	rw := max(float32(0.5), vr.W-2*inset)
	rh := max(float32(0.5), vr.H-2*inset)
	x0, y0 := vr.X+inset, vr.Y+inset
	var path ui.Path
	path.Join(ui.MiterJoin).
		MoveTo(x0, y0).LineTo(x0+rw, y0).LineTo(x0+rw, y0+rh).LineTo(x0, y0+rh).Close()
	if hasFill && fillColor.A > 0 {
		p.FillPath(&path, rgbaToStyleColor(fillColor))
	}
	if hasStroke {
		p.StrokePath(&path, strokePx, rgbaToStyleColor(strokeColor))
	}
}

// paintEllipseVector mirrors PDFium's applyCircleStampAppearance geometry (4-segment
// cubic Bezier inset by strokePx/2 when stroked) so preview matches commit 1:1.
func paintEllipseVector(p *ui.Painter, vr ui.Rect, strokeColor, fillColor RGBA, hasFill bool, strokeWidth, scale float32) {
	if vr.W <= 0 || vr.H <= 0 {
		return
	}
	lw := max(float32(1), strokeWidth)
	strokePx := lw * scale
	hasStroke := strokeColor.A > 0
	inset := float32(0)
	if hasStroke {
		inset = strokePx / 2
	}
	cx, cy := vr.X+vr.W/2, vr.Y+vr.H/2
	rx := max(float32(0.5), vr.W/2-inset)
	ry := max(float32(0.5), vr.H/2-inset)
	const k = float32(0.55228475)
	kx, ky := rx*k, ry*k
	var path ui.Path
	path.MoveTo(cx+rx, cy).
		CubeTo(cx+rx, cy+ky, cx+kx, cy+ry, cx, cy+ry).
		CubeTo(cx-kx, cy+ry, cx-rx, cy+ky, cx-rx, cy).
		CubeTo(cx-rx, cy-ky, cx-kx, cy-ry, cx, cy-ry).
		CubeTo(cx+kx, cy-ry, cx+rx, cy-ky, cx+rx, cy).
		Close()
	if hasFill && fillColor.A > 0 {
		p.FillPath(&path, rgbaToStyleColor(fillColor))
	}
	if hasStroke {
		p.StrokePath(&path, strokePx, rgbaToStyleColor(strokeColor))
	}
}

func paintLineVector(p *ui.Painter, x0, y0, x1, y1, strokeWidth, scale float32, color s.Color) {
	lw := max(float32(1), strokeWidth)
	var path ui.Path
	path.Cap(ui.RoundCap).Join(ui.RoundJoin).MoveTo(x0, y0).LineTo(x1, y1)
	p.StrokePath(&path, lw*scale, color)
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
	if color.A == 0 {
		color = RGBA{R: 255, G: 204, B: 0, A: 255}
	}
	e.paintRotatedRect(p, vr, func(r ui.Rect) {
		lw := max(float32(0.5)*scale, min(r.W, r.H)/20)
		pt := func(u, t float32) (float32, float32) {
			return r.X + u*r.W, r.Y + t*r.H
		}
		var bubble ui.Path
		bubble.Cap(ui.ButtCap).Join(ui.MiterJoin)
		x0, y0 := pt(0.025, 0.775)
		bubble.MoveTo(x0, y0)
		for _, v := range [][2]float32{
			{0.025, 0.025},
			{0.975, 0.025},
			{0.975, 0.775},
			{0.425, 0.775},
			{0.325, 0.975},
			{0.225, 0.775},
		} {
			px, py := pt(v[0], v[1])
			bubble.LineTo(px, py)
		}
		bubble.Close()
		black := s.RGB(0, 0, 0)
		p.FillPath(&bubble, rgbaToStyleColor(color))
		p.StrokePath(&bubble, lw, black)

		var lines ui.Path
		lines.Cap(ui.ButtCap)
		for _, ty := range [3]float32{0.2125, 0.40, 0.5875} {
			lx0, ly0 := pt(0.125, ty)
			lx1, ly1 := pt(0.875, ty)
			lines.MoveTo(lx0, ly0).LineTo(lx1, ly1)
		}
		p.StrokePath(&lines, lw, black)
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
		fs := a.FontSize
		if fs <= 0 {
			fs = 12
		}
		fontPx := max(float32(4), fs*scale)
		pad := 4 * scale
		textStyle := s.Of(s.FontSize(fontPx), s.LineHeight(1.25))
		if a.FontFamily != "" {
			textStyle = s.Of(s.Font(a.FontFamily), s.FontSize(fontPx), s.LineHeight(1.25))
		}
		p.Clip(r, 0, func() {
			layout := p.ShapeText(a.Contents, textStyle, max(float32(4), r.W-2*pad))
			p.Text(layout, r.X+pad, r.Y+pad, textColor)
		})
	})
}

func (e *Editor) paintInkStrokes(p *ui.Painter, page int, strokes [][]PagePoint, strokeWidth float32, color s.Color, bounds ui.Rect) {
	w := max(float32(1), strokeWidth) * e.pageScale(page, bounds)
	for _, st := range strokes {
		if len(st) < 2 {
			continue
		}
		var path ui.Path
		path.Cap(ui.ButtCap).Join(ui.MiterJoin)
		x0, y0 := e.v.pageToViewPoint(page, st[0], bounds)
		path.MoveTo(x0, y0)
		for _, pt := range st[1:] {
			x, y := e.v.pageToViewPoint(page, pt, bounds)
			path.LineTo(x, y)
		}
		p.StrokePath(&path, w, color)
	}
}

func (e *Editor) paintSelectionBox(p *ui.Painter, page int, r PageRect, bounds ui.Rect, withHandles bool) {
	vr := e.v.pageToViewRect(page, r, bounds)
	outset := ui.Rect{X: vr.X - 2, Y: vr.Y - 2, W: vr.W + 4, H: vr.H + 4}
	p.Border(outset, s.Palette.Accent, 1.5, 2)
	if !withHandles {
		return
	}
	pts := handlePositions(r)
	paintHandleCircles(p, e, page, pts[:], 4.0, bounds)
}

func (e *Editor) paintQuadSelection(p *ui.Painter, page int, quads []PageQuad, bounds ui.Rect) {
	for _, q := range quads {
		vr := e.v.pageToViewRect(page, quadBounds(q), bounds)
		outset := ui.Rect{X: vr.X - 2, Y: vr.Y - 1, W: vr.W + 4, H: vr.H + 2}
		p.Border(outset, s.Palette.Accent, 1.5, 2)
	}
}

func paintHandleCircles(p *ui.Painter, e *Editor, page int, points []PagePoint, radius float32, bounds ui.Rect) {
	accent := s.Palette.Accent
	fill := s.Palette.Surface
	for _, hp := range points {
		hx, hy := e.v.pageToViewPoint(page, hp, bounds)
		hr := ui.Rect{X: hx - radius, Y: hy - radius, W: 2 * radius, H: 2 * radius}
		p.Fill(hr, fill, radius)
		p.Border(hr, accent, 1.5, radius)
	}
}

func (e *Editor) paintArrowHandles(p *ui.Painter, page int, start, end PagePoint, bounds ui.Rect) {
	pts := [2]PagePoint{start, end}
	paintHandleCircles(p, e, page, pts[:], 4.5, bounds)
}

func (e *Editor) paintInkPreview(p *ui.Painter, page int, bounds ui.Rect) {
	if len(e.drag.points) < 2 {
		return
	}
	e.paintInkStrokes(p, page, [][]PagePoint{e.drag.points}, e.style.StrokeWidth, rgbaToStyleColor(e.effectiveColor(ToolInk)), bounds)
}

func (e *Editor) paintShapePreview(p *ui.Painter, page int, bounds ui.Rect) {
	color := e.effectiveColor(e.tool)
	stroke := rgbaToStyleColor(color)
	scale := e.pageScale(page, bounds)
	switch e.tool {
	case ToolRect:
		vr := e.v.pageToViewRect(page, e.drag.preview, bounds)
		paintRectVector(p, vr, color, e.style.FillColor, e.style.HasFill, e.style.StrokeWidth, scale)
	case ToolTextBox:
		vr := e.v.pageToViewRect(page, e.drag.preview, bounds)
		p.StrokeDashed(vr, s.Palette.Accent, 0, 1.5)
	case ToolCircle:
		vr := e.v.pageToViewRect(page, e.drag.preview, bounds)
		paintEllipseVector(p, vr, color, e.style.FillColor, e.style.HasFill, e.style.StrokeWidth, scale)
	case ToolLine:
		x0, y0 := e.v.pageToViewPoint(page, e.drag.start, bounds)
		x1, y1 := e.v.pageToViewPoint(page, e.drag.current, bounds)
		paintLineVector(p, x0, y0, x1, y1, e.style.StrokeWidth, scale, stroke)
	case ToolArrow:
		x0, y0 := e.v.pageToViewPoint(page, e.drag.start, bounds)
		x1, y1 := e.v.pageToViewPoint(page, e.drag.current, bounds)
		paintArrowVector(p, x0, y0, x1, y1, e.style.StrokeWidth, scale, stroke)
	}
}

func (e *Editor) paintImageDragPreview(p *ui.Painter, page int, bounds ui.Rect) {
	if e.drag.preview.W <= 0 || e.drag.preview.H <= 0 {
		return
	}
	vr := e.v.pageToViewRect(page, e.drag.preview, bounds)
	if e.pendingImage != nil && e.pendingImage.bitmap != nil {
		e.paintRotatedRect(p, vr, func(r ui.Rect) {
			p.Image(e.pendingImage.bitmap, r, ui.FillBox)
		})
	}
	p.Border(vr, s.Palette.Accent, 1.5, 0)
}

func paintArrowVector(p *ui.Painter, x0, y0, x1, y1, strokeWidth, scale float32, color s.Color) {
	lw := max(float32(1), strokeWidth)
	w := lw * scale
	var path ui.Path
	path.Cap(ui.RoundCap).Join(ui.RoundJoin).MoveTo(x0, y0).LineTo(x1, y1)
	dx, dy := float64(x1-x0), float64(y1-y0)
	if length := math.Hypot(dx, dy); length > 1e-3 {
		angle := math.Atan2(dy, dx)
		head := max(8.0, float64(lw)*4.0) * float64(scale)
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
		pts := handlePositions(rect)
		paintHandleCircles(p, e, page, pts[:], 4.0, bounds)
	}
}
