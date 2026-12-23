package pdfium

import "github.com/gvenusleo/mygo-pdf/internal/render"

// PagePoint is a point in displayed page coordinates (points, top-left origin,
// y downward, in the page's intrinsic orientation before temporary viewer rotation).
type PagePoint struct{ X, Y float32 }

// PageRect is a rectangle in displayed page coordinates (points, top-left origin, y downward).
type PageRect struct{ X, Y, W, H float32 }

// PageQuad holds four corners in displayed page coordinates:
// [top-left, top-right, bottom-left, bottom-right].
type PageQuad [4]PagePoint

// PageTransform converts between displayed page coordinates (top-left origin, y down,
// intrinsic page orientation) and PDF user space (bottom-left origin, y up).
type PageTransform struct {
	Left, Bottom, Right, Top float32
	Rotation                 int // intrinsic clockwise quarter turns (0..3)
}

// NewPageTransform builds a coordinate transform for the visible box and intrinsic rotation.
func NewPageTransform(left, bottom, right, top float32, rotation int) PageTransform {
	if left > right {
		left, right = right, left
	}
	if bottom > top {
		bottom, top = top, bottom
	}
	return PageTransform{Left: left, Bottom: bottom, Right: right, Top: top, Rotation: rotation & 3}
}

// DisplaySize returns the visible page width and height in points after intrinsic rotation.
func (t PageTransform) DisplaySize() render.PageSize {
	w, h := t.Right-t.Left, t.Top-t.Bottom
	if t.Rotation%2 != 0 {
		w, h = h, w
	}
	return render.PageSize{Width: w, Height: h}
}

// PageToPDF converts a displayed page point to PDF user space.
func (t PageTransform) PageToPDF(p PagePoint) (x, y float32) {
	switch t.Rotation {
	case 1:
		return t.Left + p.Y, t.Bottom + p.X
	case 2:
		return t.Right - p.X, t.Bottom + p.Y
	case 3:
		return t.Right - p.Y, t.Top - p.X
	default:
		return t.Left + p.X, t.Top - p.Y
	}
}

// PDFToPage converts a PDF user-space point to displayed page coordinates.
func (t PageTransform) PDFToPage(x, y float32) PagePoint {
	switch t.Rotation {
	case 1:
		return PagePoint{X: y - t.Bottom, Y: x - t.Left}
	case 2:
		return PagePoint{X: t.Right - x, Y: y - t.Bottom}
	case 3:
		return PagePoint{X: t.Top - y, Y: t.Right - x}
	default:
		return PagePoint{X: x - t.Left, Y: t.Top - y}
	}
}

// RectToPDF converts a displayed page rectangle to PDFium's FS_RECTF (left, top, right, bottom).
func (t PageTransform) RectToPDF(r PageRect) pdfRect {
	x1, y1 := t.PageToPDF(PagePoint{X: r.X, Y: r.Y})
	x2, y2 := t.PageToPDF(PagePoint{X: r.X + r.W, Y: r.Y + r.H})
	return pdfRect{
		left:   min(x1, x2),
		bottom: min(y1, y2),
		right:  max(x1, x2),
		top:    max(y1, y2),
	}
}

// PDFToRect converts PDFium's FS_RECTF to a displayed page rectangle.
func (t PageTransform) PDFToRect(r pdfRect) PageRect {
	a := t.PDFToPage(r.left, r.top)
	b := t.PDFToPage(r.right, r.bottom)
	x0, x1 := min(a.X, b.X), max(a.X, b.X)
	y0, y1 := min(a.Y, b.Y), max(a.Y, b.Y)
	return PageRect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

// QuadToPDF converts a displayed page quad to PDFium's FS_QUADPOINTSF.
func (t PageTransform) QuadToPDF(q PageQuad) pdfQuadPoints {
	x1, y1 := t.PageToPDF(q[0])
	x2, y2 := t.PageToPDF(q[1])
	x3, y3 := t.PageToPDF(q[2])
	x4, y4 := t.PageToPDF(q[3])
	return pdfQuadPoints{x1: x1, y1: y1, x2: x2, y2: y2, x3: x3, y3: y3, x4: x4, y4: y4}
}

// PDFToQuad converts PDFium's FS_QUADPOINTSF to a displayed page quad.
func (t PageTransform) PDFToQuad(q pdfQuadPoints) PageQuad {
	return PageQuad{
		t.PDFToPage(q.x1, q.y1),
		t.PDFToPage(q.x2, q.y2),
		t.PDFToPage(q.x3, q.y3),
		t.PDFToPage(q.x4, q.y4),
	}
}

func normalizeBox(l, b, r, t float32) (float32, float32, float32, float32) {
	if l > r {
		l, r = r, l
	}
	if b > t {
		b, t = t, b
	}
	return l, b, r, t
}

// pageTransform reads the page's visible box and intrinsic rotation under mu.
// FPDF_GetPageBoundingBox resolves inherited /MediaBox and /CropBox from parent
// /Pages tree nodes, unlike FPDFPage_GetMediaBox/GetCropBox which only inspect
// direct page dictionaries.
func (e *Engine) pageTransform(doc *Document, page uintptr, index int) PageTransform {
	rot := 0
	if e.pageRotation != nil {
		rot = int(e.pageRotation(page)) & 3
	}
	if e.pageBounds != nil {
		var bbox pdfRect
		if e.pageBounds(page, &bbox) != 0 {
			l, b, r, top := normalizeBox(bbox.left, bbox.bottom, bbox.right, bbox.top)
			if r-l >= 0.01 && top-b >= 0.01 {
				return NewPageTransform(l, b, r, top, rot)
			}
		}
	}
	var ml, mb, mr, mt float32
	hasMedia := e.getMediaBox != nil && e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0
	var cl, cb, cr, ct float32
	hasCrop := e.getCropBox != nil && e.getCropBox(page, &cl, &cb, &cr, &ct) != 0
	if hasMedia {
		ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
	}
	if hasCrop {
		cl, cb, cr, ct = normalizeBox(cl, cb, cr, ct)
	}
	if hasMedia && hasCrop {
		l, b, r, top := max(ml, cl), max(mb, cb), min(mr, cr), min(mt, ct)
		if r-l >= 0.01 && top-b >= 0.01 {
			return NewPageTransform(l, b, r, top, rot)
		}
		return NewPageTransform(ml, mb, mr, mt, rot)
	}
	if hasCrop {
		return NewPageTransform(cl, cb, cr, ct, rot)
	}
	if hasMedia {
		return NewPageTransform(ml, mb, mr, mt, rot)
	}
	var size render.PageSize
	if index >= 0 && index < len(doc.Pages) {
		size = doc.Pages[index]
	}
	if (size.Width <= 0 || size.Height <= 0) && index >= 0 {
		if read, err := e.readSize(doc, index); err == nil {
			size = read
		}
	}
	if rot%2 != 0 {
		size.Width, size.Height = size.Height, size.Width
	}
	return NewPageTransform(0, 0, size.Width, size.Height, rot)
}

// pageMediaOrBBox returns the page's effective uncropped bounding box in PDF
// user space, falling back to FPDF_GetPageBoundingBox when /MediaBox is inherited.
func (e *Engine) pageMediaOrBBox(page uintptr) (l, b, r, top float32, ok bool) {
	if e.getMediaBox != nil && e.getMediaBox(page, &l, &b, &r, &top) != 0 {
		l, b, r, top = normalizeBox(l, b, r, top)
		if r-l >= 0.01 && top-b >= 0.01 {
			return l, b, r, top, true
		}
	}
	if e.pageBounds != nil {
		var bbox pdfRect
		if e.pageBounds(page, &bbox) != 0 {
			l, b, r, top = normalizeBox(bbox.left, bbox.bottom, bbox.right, bbox.top)
			if r-l >= 0.01 && top-b >= 0.01 {
				return l, b, r, top, true
			}
		}
	}
	return 0, 0, 0, 0, false
}
