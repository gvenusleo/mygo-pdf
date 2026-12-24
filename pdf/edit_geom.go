package pdf

import (
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (e *Editor) clampToPage(page int, pt PagePoint) PagePoint {
	size := e.v.layout.Geometry.Size(page)
	if size.Width <= 0 || size.Height <= 0 {
		return pt
	}
	return PagePoint{
		X: max(float32(0), min(size.Width, pt.X)),
		Y: max(float32(0), min(size.Height, pt.Y)),
	}
}

func clampRectToPage(size pageSize, r PageRect) PageRect {
	if size.Width <= 0 || size.Height <= 0 {
		return r
	}
	r.W = min(r.W, size.Width)
	r.H = min(r.H, size.Height)
	r.X = max(float32(0), min(r.X, max(float32(0), size.Width-r.W)))
	r.Y = max(float32(0), min(r.Y, max(float32(0), size.Height-r.H)))
	return r
}

func rectContains(r PageRect, pt PagePoint) bool {
	return pt.X >= r.X && pt.X <= r.X+r.W && pt.Y >= r.Y && pt.Y <= r.Y+r.H
}

func rectContainsExpanded(r PageRect, pt PagePoint, tol float32) bool {
	return pt.X >= r.X-tol && pt.X <= r.X+r.W+tol && pt.Y >= r.Y-tol && pt.Y <= r.Y+r.H+tol
}

// pageScale returns DIPs per PDF point for page using the layout's computed scale.
func (e *Editor) pageScale(page int, bounds ui.Rect) float32 {
	if e.v.layout.Scale > 0 {
		return float32(e.v.layout.Scale)
	}
	size := e.v.layout.Size(page)
	if bounds.W <= 0 || size.Width <= 0 {
		return 1
	}
	return bounds.W / size.Width
}

func (e *Editor) hitTolerance(page int, bounds ui.Rect) float32 {
	scale := e.pageScale(page, bounds)
	if scale <= 0 {
		return 6
	}
	// Keep hit tolerance around 6 DIPs regardless of zoom level or rotation.
	return max(3, 6/scale)
}

func rotateDelta(dx, dy float32, quarterTurns int) (float32, float32) {
	switch quarterTurns & 3 {
	case 1:
		return -dy, dx
	case 2:
		return -dx, -dy
	case 3:
		return dy, -dx
	default:
		return dx, dy
	}
}

func (e *Editor) hitAnnotation(page int, pt PagePoint, tol float32) (Annotation, bool) {
	return e.hitAnnotationFilter(page, pt, tol, false)
}

func (e *Editor) hitAnnotationFilter(page int, pt PagePoint, tol float32, skipMarkup bool) (Annotation, bool) {
	list := e.annots[page]
	for i := len(list) - 1; i >= 0; i-- {
		a := list[i]
		if !a.Editable {
			continue
		}
		if skipMarkup && isTextMarkupKind(a.Kind) {
			continue
		}
		if annotHitTest(a, pt, tol) {
			return a, true
		}
	}
	return Annotation{}, false
}

func annotHitTest(a Annotation, pt PagePoint, tol float32) bool {
	switch a.Kind {
	case AnnotationArrow, AnnotationLine:
		return pointSegmentDist(pt, a.LineStart, a.LineEnd) <= tol+max(float32(2), a.StrokeWidth/2)
	case AnnotationInk:
		if len(a.Strokes) == 0 {
			break
		}
		limit := tol + max(float32(2), a.StrokeWidth/2)
		// Fast AABB pre-check avoids scanning every stroke segment on passive pointer moves.
		if a.Rect.W > 0 && a.Rect.H > 0 && !rectContainsExpanded(a.Rect, pt, limit) {
			return false
		}
		for _, stroke := range a.Strokes {
			if len(stroke) == 1 && float32(math.Hypot(float64(pt.X-stroke[0].X), float64(pt.Y-stroke[0].Y))) <= limit {
				return true
			}
			for j := 1; j < len(stroke); j++ {
				if pointSegmentDist(pt, stroke[j-1], stroke[j]) <= limit {
					return true
				}
			}
		}
		return false
	case AnnotationHighlight, AnnotationUnderline, AnnotationStrikeout:
		if len(a.Quads) > 0 {
			for _, q := range a.Quads {
				if quadContains(q, pt, tol) {
					return true
				}
			}
			return false
		}
	}
	return rectContainsExpanded(a.Rect, pt, tol)
}

func quadBounds(q PageQuad) PageRect {
	minX, minY := q[0].X, q[0].Y
	maxX, maxY := minX, minY
	for _, p := range q[1:] {
		minX, minY = min(minX, p.X), min(minY, p.Y)
		maxX, maxY = max(maxX, p.X), max(maxY, p.Y)
	}
	return PageRect{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
}

func quadContains(q PageQuad, pt PagePoint, tol float32) bool {
	return rectContainsExpanded(quadBounds(q), pt, tol)
}

// forEachSelectionLine merges contiguous selected character boxes into line-level
// normalized rectangles shared by selection painting and text-markup creation.
func forEachSelectionLine(page int, sel textRange, data *geometry, canonicalBounds ui.Rect, fn func(ui.Rect)) {
	if data == nil || len(data.Chars) == 0 || page < sel.First.Page || page > sel.Last.Page {
		return
	}
	start, end := 0, len(data.Chars)
	if page == sel.First.Page {
		start = min(sel.First.Index, end)
	}
	if page == sel.Last.Page {
		end = min(end, sel.Last.Index+1)
	}
	var line, prev ui.Rect
	var wasVert bool
	for i := min(start, end); i < end; i++ {
		rect, vert := ui.Rect(data.Chars[i]), false
		if i < len(data.Selection) {
			rect, vert = ui.Rect(data.Selection[i].Rect), data.Selection[i].Vertical
		}
		if rect.W <= 0 || rect.H <= 0 {
			continue
		}
		if line.W > 0 && vert == wasVert && sameSelectionLine(prev, rect, canonicalBounds, vert) {
			x, y := min(line.X, rect.X), min(line.Y, rect.Y)
			line = ui.Rect{X: x, Y: y, W: max(line.X+line.W, rect.X+rect.W) - x, H: max(line.Y+line.H, rect.Y+rect.H) - y}
		} else {
			if line.W > 0 && line.H > 0 {
				fn(line)
			}
			line = rect
		}
		prev, wasVert = rect, vert
	}
	if line.W > 0 && line.H > 0 {
		fn(line)
	}
}

func selectionQuadsFromGeometry(page int, sel textRange, data *geometry, size PageSize) []PageQuad {
	if size.Width <= 0 || size.Height <= 0 {
		return nil
	}
	var quads []PageQuad
	forEachSelectionLine(page, sel, data, ui.Rect{W: size.Width, H: size.Height}, func(line ui.Rect) {
		x0, y0 := line.X*size.Width, line.Y*size.Height
		x1, y1 := (line.X+line.W)*size.Width, (line.Y+line.H)*size.Height
		quads = append(quads, PageQuad{
			{X: x0, Y: y0}, {X: x1, Y: y0}, {X: x0, Y: y1}, {X: x1, Y: y1},
		})
	})
	return quads
}

func annotMovable(k AnnotationKind) bool {
	return k == AnnotationNote || k == AnnotationRect || k == AnnotationCircle ||
		k == AnnotationLine || k == AnnotationArrow || k == AnnotationTextBox ||
		k == AnnotationInk || k == AnnotationImage
}

func annotResizable(k AnnotationKind) bool {
	return k == AnnotationRect || k == AnnotationCircle || k == AnnotationTextBox || k == AnnotationImage
}

func isLineKind(k AnnotationKind) bool {
	return k == AnnotationArrow || k == AnnotationLine
}

func handlePositions(r PageRect) [8]PagePoint {
	mx, my := r.X+r.W/2, r.Y+r.H/2
	return [8]PagePoint{
		{X: r.X, Y: r.Y}, {X: mx, Y: r.Y}, {X: r.X + r.W, Y: r.Y},
		{X: r.X + r.W, Y: my}, {X: r.X + r.W, Y: r.Y + r.H},
		{X: mx, Y: r.Y + r.H}, {X: r.X, Y: r.Y + r.H}, {X: r.X, Y: my},
	}
}

func hitResizeHandle(r PageRect, pt PagePoint, tol float32) resizeHandle {
	for i, h := range handlePositions(r) {
		if math.Abs(float64(pt.X-h.X)) <= float64(tol) && math.Abs(float64(pt.Y-h.Y)) <= float64(tol) {
			return resizeHandle(i)
		}
	}
	return handleNone
}

func hitArrowHandle(a Annotation, pt PagePoint, tol float32) resizeHandle {
	limit := float64(max(tol, 7))
	if math.Hypot(float64(pt.X-a.LineEnd.X), float64(pt.Y-a.LineEnd.Y)) <= limit {
		return handleArrowEnd
	}
	if math.Hypot(float64(pt.X-a.LineStart.X), float64(pt.Y-a.LineStart.Y)) <= limit {
		return handleArrowStart
	}
	return handleNone
}

func handleCursor(h resizeHandle, rotation int) s.CursorShape {
	odd := rotation&1 != 0
	switch h {
	case handleNW, handleSE:
		if odd {
			return s.CursorResizeNESW
		}
		return s.CursorResizeNWSE
	case handleNE, handleSW:
		if odd {
			return s.CursorResizeNWSE
		}
		return s.CursorResizeNESW
	case handleN, handleS:
		if odd {
			return s.CursorResizeEW
		}
		return s.CursorResizeNS
	case handleE, handleW:
		if odd {
			return s.CursorResizeNS
		}
		return s.CursorResizeEW
	case handleArrowStart, handleArrowEnd:
		return s.CursorCrosshair
	default:
		return s.CursorDefault
	}
}

func applyResizeHandle(orig PageRect, h resizeHandle, pt PagePoint) PageRect {
	x0, y0, x1, y1 := orig.X, orig.Y, orig.X+orig.W, orig.Y+orig.H
	switch h {
	case handleNW:
		x0, y0 = pt.X, pt.Y
	case handleN:
		y0 = pt.Y
	case handleNE:
		x1, y0 = pt.X, pt.Y
	case handleE:
		x1 = pt.X
	case handleSE:
		x1, y1 = pt.X, pt.Y
	case handleS:
		y1 = pt.Y
	case handleSW:
		x0, y1 = pt.X, pt.Y
	case handleW:
		x0 = pt.X
	}
	l, r := min(x0, x1), max(x0, x1)
	t, b := min(y0, y1), max(y0, y1)
	return PageRect{X: l, Y: t, W: max(8, r-l), H: max(8, b-t)}
}

func applyResizeHandleProportional(orig PageRect, h resizeHandle, pt PagePoint, limit pageSize) PageRect {
	if orig.W <= 0 || orig.H <= 0 {
		return applyResizeHandle(orig, h, pt)
	}
	var ax, ay float32
	switch h {
	case handleNW:
		ax, ay = orig.X+orig.W, orig.Y+orig.H
	case handleNE:
		ax, ay = orig.X, orig.Y+orig.H
	case handleSE:
		ax, ay = orig.X, orig.Y
	case handleSW:
		ax, ay = orig.X+orig.W, orig.Y
	default:
		return applyResizeHandle(orig, h, pt)
	}
	ratio := orig.W / orig.H
	dx, dy := float64(pt.X-ax), float64(pt.Y-ay)
	w := max(float32(8), float32(math.Abs(dx)))
	hh := max(float32(8), float32(math.Abs(dy)))
	if w/hh > ratio {
		hh = max(float32(8), w/ratio)
	} else {
		w = max(float32(8), hh*ratio)
	}
	// Clamp proportionally so neither axis extends outside page bounds.
	if limit.Width > 0 && limit.Height > 0 {
		maxW := ax
		if dx >= 0 {
			maxW = limit.Width - ax
		}
		maxH := ay
		if dy >= 0 {
			maxH = limit.Height - ay
		}
		if maxW > 0 && w > maxW {
			w = maxW
			hh = max(float32(8), w/ratio)
		}
		if maxH > 0 && hh > maxH {
			hh = maxH
			w = max(float32(8), hh*ratio)
		}
	}
	x1 := ax + float32(math.Copysign(float64(w), dx))
	y1 := ay + float32(math.Copysign(float64(hh), dy))
	return PageRect{X: min(ax, x1), Y: min(ay, y1), W: max(8, float32(math.Abs(float64(x1-ax)))), H: max(8, float32(math.Abs(float64(y1-ay))))}
}

func isTextMarkupKind(k AnnotationKind) bool {
	return k == AnnotationHighlight || k == AnnotationUnderline || k == AnnotationStrikeout
}

func rectFromPoints(a, b PagePoint) PageRect {
	x0, x1 := min(a.X, b.X), max(a.X, b.X)
	y0, y1 := min(a.Y, b.Y), max(a.Y, b.Y)
	return PageRect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

func snapShapePoint(tool Tool, start, pt PagePoint, limit pageSize) PagePoint {
	switch tool {
	case ToolArrow, ToolLine:
		return snapArrowAngle(start, pt, limit)
	case ToolRect, ToolCircle:
		dx, dy := float64(pt.X-start.X), float64(pt.Y-start.Y)
		side := max(math.Abs(dx), math.Abs(dy))
		if limit.Width > 0 && limit.Height > 0 {
			maxX := float64(start.X)
			if dx >= 0 {
				maxX = float64(limit.Width - start.X)
			}
			maxY := float64(start.Y)
			if dy >= 0 {
				maxY = float64(limit.Height - start.Y)
			}
			side = min(side, max(0, min(maxX, maxY)))
		}
		return PagePoint{
			X: start.X + float32(math.Copysign(side, dx)),
			Y: start.Y + float32(math.Copysign(side, dy)),
		}
	default:
		return pt
	}
}

func snapArrowAngle(origin, pt PagePoint, limit pageSize) PagePoint {
	dx, dy := float64(pt.X-origin.X), float64(pt.Y-origin.Y)
	length := math.Hypot(dx, dy)
	if length < 1e-3 {
		return pt
	}
	const step = math.Pi / 4
	angle := math.Round(math.Atan2(dy, dx)/step) * step
	ux, uy := math.Cos(angle), math.Sin(angle)
	if limit.Width > 0 && limit.Height > 0 {
		if ux > 1e-6 {
			length = min(length, max(0, float64(limit.Width-origin.X)/ux))
		} else if ux < -1e-6 {
			length = min(length, max(0, float64(origin.X)/(-ux)))
		}
		if uy > 1e-6 {
			length = min(length, max(0, float64(limit.Height-origin.Y)/uy))
		} else if uy < -1e-6 {
			length = min(length, max(0, float64(origin.Y)/(-uy)))
		}
	}
	return PagePoint{
		X: origin.X + float32(length*ux),
		Y: origin.Y + float32(length*uy),
	}
}

func arrowBoundingRect(start, end PagePoint, strokeWidth float32) PageRect {
	return lineBoundingRect(start, end, strokeWidth, true)
}

func lineBoundingRect(start, end PagePoint, strokeWidth float32, arrow bool) PageRect {
	pad := max(float32(4), strokeWidth*2)
	if arrow {
		pad = max(float32(10), strokeWidth*4)
	}
	x0, x1 := min(start.X, end.X), max(start.X, end.X)
	y0, y1 := min(start.Y, end.Y), max(start.Y, end.Y)
	return PageRect{X: x0 - pad, Y: y0 - pad, W: max(1, x1-x0) + 2*pad, H: max(1, y1-y0) + 2*pad}
}

func strokesBoundingRect(strokes [][]PagePoint, strokeWidth float32) PageRect {
	var set bool
	var minX, minY, maxX, maxY float32
	for _, st := range strokes {
		for _, p := range st {
			if !set {
				minX, minY, maxX, maxY, set = p.X, p.Y, p.X, p.Y, true
			} else {
				minX, minY = min(minX, p.X), min(minY, p.Y)
				maxX, maxY = max(maxX, p.X), max(maxY, p.Y)
			}
		}
	}
	if !set {
		return PageRect{}
	}
	pad := max(float32(2), strokeWidth)
	return PageRect{X: minX - pad, Y: minY - pad, W: max(1, maxX-minX) + 2*pad, H: max(1, maxY-minY) + 2*pad}
}

func translateStrokes(src [][]PagePoint, dx, dy float32) [][]PagePoint {
	out := make([][]PagePoint, len(src))
	for i, st := range src {
		dst := make([]PagePoint, len(st))
		for j, p := range st {
			dst[j] = PagePoint{X: p.X + dx, Y: p.Y + dy}
		}
		out[i] = dst
	}
	return out
}

// thinInkStroke simplifies a polyline with Ramer-Douglas-Peucker to keep saved
// InkList streams compact while preserving smooth curves.
func thinInkStroke(pts []PagePoint, eps float32) []PagePoint {
	if len(pts) <= 2 || eps <= 0 {
		return pts
	}
	a, b := pts[0], pts[len(pts)-1]
	maxDist, idx := float32(0), 0
	for i := 1; i < len(pts)-1; i++ {
		if d := pointSegmentDist(pts[i], a, b); d > maxDist {
			maxDist, idx = d, i
		}
	}
	if maxDist <= eps {
		return []PagePoint{a, b}
	}
	left := thinInkStroke(pts[:idx+1], eps)
	right := thinInkStroke(pts[idx:], eps)
	return append(left[:len(left)-1], right...)
}

func pointSegmentDist(p, a, b PagePoint) float32 {
	dx, dy := b.X-a.X, b.Y-a.Y
	l2 := dx*dx + dy*dy
	if l2 < 1e-6 {
		return float32(math.Hypot(float64(p.X-a.X), float64(p.Y-a.Y)))
	}
	t := max(float32(0), min(float32(1), ((p.X-a.X)*dx+(p.Y-a.Y)*dy)/l2))
	projX, projY := a.X+t*dx, a.Y+t*dy
	return float32(math.Hypot(float64(p.X-projX), float64(p.Y-projY)))
}
