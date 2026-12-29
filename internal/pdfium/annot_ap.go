package pdfium

import (
	"fmt"
	"math"
	"strings"
	"time"
)

func (e *Engine) isPreservedAppearanceAnnot(annot uintptr, subtype AnnotationSubtype, spec Annotation, updating bool) bool {
	if !updating {
		return false
	}
	switch subtype {
	case AnnotLine:
		// Native PDF /Line annotations have no FPDFAnnot_SetLine API; keep /AP intact.
		return true
	case AnnotStamp:
		subj := e.annotString(annot, "Subj")
		if subj == "mygo-image" {
			return spec.Image == nil && len(spec.ImageData) == 0
		}
		// External third-party Stamp annotations: preserve their appearance stream on move/resize.
		return subj != "mygo-arrow" && subj != "mygo-line" && subj != "mygo-rect" && subj != "mygo-circle" && subj != "mygo-textbox"
	default:
		return false
	}
}

func (e *Engine) populateAnnot(doc *Document, annot uintptr, tr PageTransform, spec Annotation, subtype AnnotationSubtype, fontData []byte, prepImg preparedImage, updating bool) error {
	if spec.ID != "" && !isSyntheticFallbackID(spec.ID) {
		e.setAnnotString(annot, "NM", spec.ID)
	}
	rect := spec.Rect
	if rect.W <= 0 || rect.H <= 0 {
		rect = boundingRectFromSpec(spec)
	}
	spec.Rect = rect
	pdfR := tr.RectToPDF(rect)
	if e.annotSetRect(annot, &pdfR) == 0 {
		return fmt.Errorf("PDFium failed to set annotation rect")
	}
	// Record ISO 32000-1 modification timestamp so other PDF readers see updated /M dates.
	e.setAnnotString(annot, "M", formatPDFDate(time.Now()))
	if e.isPreservedAppearanceAnnot(annot, subtype, spec, updating) {
		if spec.Contents != "" || e.annotString(annot, "Contents") != "" {
			e.setAnnotString(annot, "Contents", spec.Contents)
		}
		return nil
	}
	// Clear existing /AP before FPDFAnnot_SetColor because PDFium refuses color
	// writes on annotations that already carry an appearance stream.
	if e.annotSetAP != nil {
		e.annotSetAP(annot, annotAPNormal, nil)
	}
	e.setAnnotString(annot, "mygo_color", formatAnnotColors(spec.Color, spec.Interior, spec.HasInterior))
	if e.annotSetColor != nil {
		if spec.HasInterior && spec.Interior.A > 0 {
			e.annotSetColor(annot, annotColorInterior, uint32(spec.Interior.R), uint32(spec.Interior.G), uint32(spec.Interior.B), uint32(spec.Interior.A))
		}
		// Write stroke color after interior color so /CA reflects the primary color's alpha.
		if spec.Color.A > 0 {
			e.annotSetColor(annot, annotColorStroke, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
		}
	}
	if e.annotSetBorder != nil && spec.StrokeWidth > 0 {
		e.annotSetBorder(annot, 0, 0, spec.StrokeWidth)
	}
	if spec.Contents != "" || subtype == AnnotText || subtype == AnnotFreeText || spec.Subtype == AnnotFreeText {
		e.setAnnotString(annot, "Contents", spec.Contents)
	}
	return e.populateAnnotGeometry(doc, annot, tr, spec, subtype, pdfR, fontData, prepImg)
}

func (e *Engine) populateAnnotGeometry(doc *Document, annot uintptr, tr PageTransform, spec Annotation, subtype AnnotationSubtype, pdfR pdfRect, fontData []byte, prepImg preparedImage) error {
	switch subtype {
	case AnnotText:
		if e.annotSetAP != nil {
			ap := buildTextNoteAP(tr, spec)
			u16 := encodeUTF16(ap)
			e.annotSetAP(annot, annotAPNormal, &u16[0])
		}
	case AnnotHighlight, AnnotUnderline, AnnotStrikeout:
		if e.annotAppendQuad == nil {
			return nil
		}
		existing := 0
		if e.annotCountQuads != nil {
			existing = int(e.annotCountQuads(annot))
		}
		for i, q := range spec.Quads {
			pq := tr.QuadToPDF(q)
			if i < existing && e.annotSetQuad != nil {
				e.annotSetQuad(annot, uintptr(i), &pq)
			} else {
				e.annotAppendQuad(annot, &pq)
			}
		}
		if e.annotSetAP != nil {
			e.annotSetAP(annot, annotAPNormal, nil)
		}
	case AnnotInk:
		if e.annotRemoveInkList != nil {
			e.annotRemoveInkList(annot)
		}
		for _, stroke := range spec.Strokes {
			if len(stroke) == 0 || e.annotAddInkStroke == nil {
				continue
			}
			pts := make([]pdfPoint, len(stroke))
			for i, p := range stroke {
				pts[i].x, pts[i].y = tr.PageToPDF(p)
			}
			e.annotAddInkStroke(annot, &pts[0], uintptr(len(pts)))
		}
		if e.annotSetAP != nil {
			e.annotSetAP(annot, annotAPNormal, nil)
		}
	case AnnotSquare:
		if e.annotSetAP != nil {
			ap := buildSquareAP(pdfR, spec)
			u16 := encodeUTF16(ap)
			e.annotSetAP(annot, annotAPNormal, &u16[0])
		}
	case AnnotCircle:
		if e.annotSetAP != nil {
			ap := buildCircleAP(pdfR, spec)
			u16 := encodeUTF16(ap)
			e.annotSetAP(annot, annotAPNormal, &u16[0])
		}
	case AnnotFreeText:
		return e.applyFreeTextAppearance(doc, annot, tr, spec, pdfR, fontData)
	case AnnotStamp:
		return e.populateStampGeometry(doc, annot, tr, spec, pdfR, fontData, prepImg)
	}
	return nil
}

func (e *Engine) populateStampGeometry(doc *Document, annot uintptr, tr PageTransform, spec Annotation, pdfR pdfRect, fontData []byte, prepImg preparedImage) error {
	subj := e.annotString(annot, "Subj")
	switch {
	case spec.IsImage || subj == "mygo-image":
		return e.applyImageStampAppearance(doc, annot, tr, spec, prepImg)
	case spec.Arrow || subj == "mygo-arrow":
		return e.applyLineAppearance(annot, tr, spec, true)
	case spec.Subtype == AnnotLine || subj == "mygo-line":
		return e.applyLineAppearance(annot, tr, spec, false)
	case spec.Subtype == AnnotSquare || subj == "mygo-rect":
		return e.applyRectStampAppearance(annot, pdfR, spec)
	case spec.Subtype == AnnotCircle || subj == "mygo-circle":
		return e.applyCircleStampAppearance(annot, pdfR, spec)
	case spec.Subtype == AnnotFreeText || subj == "mygo-textbox":
		return e.applyFreeTextAppearance(doc, annot, tr, spec, pdfR, fontData)
	}
	return nil
}

func (e *Engine) applyImageStampAppearance(doc *Document, annot uintptr, tr PageTransform, spec Annotation, prepImg preparedImage) error {
	e.setAnnotString(annot, "Subj", "mygo-image")
	if e.annotAppendObj == nil || e.newImageObj == nil || e.imageSetMatrix == nil || e.objDestroy == nil {
		return fmt.Errorf("%w: PDFium image stamp unavailable", ErrUnsupported)
	}
	imgObj, err := e.createImageObjectLocked(doc, tr, spec.Rect, prepImg)
	if err != nil {
		return err
	}
	if e.annotAppendObj(annot, imgObj) == 0 {
		e.objDestroy(imgObj)
		return fmt.Errorf("PDFium failed to attach image to stamp annotation")
	}
	return nil
}

func (e *Engine) applyRectStampAppearance(annot uintptr, pdfR pdfRect, spec Annotation) error {
	e.setAnnotString(annot, "Subj", "mygo-rect")
	lw := max(float32(1), spec.StrokeWidth)
	e.setAnnotString(annot, "mygo_width", fmt.Sprintf("%.3f", lw))
	if e.annotAppendObj == nil || e.createRectObj == nil || e.pathDrawMode == nil || e.objDestroy == nil {
		return nil
	}
	inset := float32(0)
	if spec.Color.A > 0 {
		inset = lw / 2
	}
	rw := max(float32(0.5), (pdfR.right-pdfR.left)-2*inset)
	rh := max(float32(0.5), (pdfR.top-pdfR.bottom)-2*inset)
	obj := e.createRectObj(pdfR.left+inset, pdfR.bottom+inset, rw, rh)
	if obj == 0 {
		return nil
	}
	e.styleShapeObject(obj, spec, lw)
	if e.annotAppendObj(annot, obj) == 0 {
		e.objDestroy(obj)
	}
	return nil
}

func (e *Engine) applyCircleStampAppearance(annot uintptr, pdfR pdfRect, spec Annotation) error {
	e.setAnnotString(annot, "Subj", "mygo-circle")
	lw := max(float32(1), spec.StrokeWidth)
	e.setAnnotString(annot, "mygo_width", fmt.Sprintf("%.3f", lw))
	if e.annotAppendObj == nil || e.createPath == nil || e.pathBezierTo == nil || e.pathDrawMode == nil || e.objDestroy == nil {
		return nil
	}
	inset := float32(0)
	if spec.Color.A > 0 {
		inset = lw / 2
	}
	cx := (pdfR.left + pdfR.right) / 2
	cy := (pdfR.bottom + pdfR.top) / 2
	rx := max(float32(0.5), (pdfR.right-pdfR.left)/2-inset)
	ry := max(float32(0.5), (pdfR.top-pdfR.bottom)/2-inset)
	const k = float32(0.55228475)
	kx, ky := rx*k, ry*k
	path := e.createPath(cx+rx, cy)
	if path == 0 {
		return nil
	}
	e.pathBezierTo(path, cx+rx, cy+ky, cx+kx, cy+ry, cx, cy+ry)
	e.pathBezierTo(path, cx-kx, cy+ry, cx-rx, cy+ky, cx-rx, cy)
	e.pathBezierTo(path, cx-rx, cy-ky, cx-kx, cy-ry, cx, cy-ry)
	e.pathBezierTo(path, cx+kx, cy-ry, cx+rx, cy-ky, cx+rx, cy)
	if e.pathClose != nil {
		e.pathClose(path)
	}
	e.styleShapeObject(path, spec, lw)
	if e.annotAppendObj(annot, path) == 0 {
		e.objDestroy(path)
	}
	return nil
}

func (e *Engine) styleShapeObject(obj uintptr, spec Annotation, lw float32) {
	fillMode := pathFillNone
	if spec.HasInterior && spec.Interior.A > 0 && e.objSetFill != nil {
		e.objSetFill(obj, uint32(spec.Interior.R), uint32(spec.Interior.G), uint32(spec.Interior.B), uint32(spec.Interior.A))
		fillMode = pathFillAlternate
	}
	strokeFlag := int32(0)
	if spec.Color.A > 0 && e.objSetStroke != nil && e.objSetStrokeW != nil {
		e.objSetStroke(obj, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
		e.objSetStrokeW(obj, lw)
		strokeFlag = 1
	}
	e.pathDrawMode(obj, fillMode, strokeFlag)
}

func (e *Engine) applyLineAppearance(annot uintptr, tr PageTransform, spec Annotation, withArrow bool) error {
	if withArrow {
		e.setAnnotString(annot, "Subj", "mygo-arrow")
	} else {
		e.setAnnotString(annot, "Subj", "mygo-line")
	}
	x0, y0 := tr.PageToPDF(spec.LineStart)
	x1, y1 := tr.PageToPDF(spec.LineEnd)
	// Persist PDF user-space endpoints so page rotations and crops keep hit-testing and handles aligned.
	e.setAnnotString(annot, "mygo_line_pdf", fmt.Sprintf("%.3f,%.3f,%.3f,%.3f", x0, y0, x1, y1))
	width := max(float32(1), spec.StrokeWidth)
	e.setAnnotString(annot, "mygo_width", fmt.Sprintf("%.3f", width))
	if e.annotAppendObj == nil || e.createPath == nil || e.pathMoveTo == nil || e.pathLineTo == nil ||
		e.objSetStroke == nil || e.objSetStrokeW == nil || e.pathDrawMode == nil || e.objDestroy == nil {
		return nil
	}
	path := e.createPath(x0, y0)
	if path == 0 {
		return nil
	}
	e.pathLineTo(path, x1, y1)
	if withArrow {
		// Add two arrowhead barbs at 28 degrees from the shaft.
		dx, dy := float64(x1-x0), float64(y1-y0)
		if length := math.Hypot(dx, dy); length > 1e-3 {
			angle := math.Atan2(dy, dx)
			head := max(8.0, float64(width)*4.0)
			spread := 28.0 * math.Pi / 180.0
			lx := x1 - float32(head*math.Cos(angle-spread))
			ly := y1 - float32(head*math.Sin(angle-spread))
			rx := x1 - float32(head*math.Cos(angle+spread))
			ry := y1 - float32(head*math.Sin(angle+spread))
			e.pathMoveTo(path, lx, ly)
			e.pathLineTo(path, x1, y1)
			e.pathLineTo(path, rx, ry)
		}
	}
	e.objSetStroke(path, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
	e.objSetStrokeW(path, width)
	if e.objSetLineCap != nil {
		e.objSetLineCap(path, 1) // FPDF_LINECAP_ROUND
	}
	if e.objSetLineJoin != nil {
		e.objSetLineJoin(path, 1) // FPDF_LINEJOIN_ROUND
	}
	e.pathDrawMode(path, pathFillNone, 1)
	if e.annotAppendObj(annot, path) == 0 {
		e.objDestroy(path)
	}
	return nil
}

func (e *Engine) applyFreeTextAppearance(doc *Document, annot uintptr, tr PageTransform, spec Annotation, pdfR pdfRect, fontData []byte) error {
	size := spec.FontSize
	if size <= 0 {
		size = 12
	}
	r := float32(spec.Color.R) / 255
	g := float32(spec.Color.G) / 255
	b := float32(spec.Color.B) / 255
	// Note: /DA references /Helv because PDFium does not expose /DR/Font mutation for
	// custom embedded .ttf fonts; the actual font family is stored in mygo_font.
	e.setAnnotString(annot, "DA", fmt.Sprintf("%.3f %.3f %.3f rg /Helv %.2f Tf", r, g, b, size))
	if spec.FontFamily != "" || e.annotString(annot, "mygo_font") != "" {
		e.setAnnotString(annot, "mygo_font", spec.FontFamily)
	}
	actualSubtype := AnnotationSubtype(e.annotSubtype(annot))
	if actualSubtype == AnnotStamp {
		e.setAnnotString(annot, "Subj", "mygo-textbox")
	}

	if e.annotObjSupported != nil && e.annotObjSupported(int32(actualSubtype)) != 0 &&
		e.createTextObj != nil && e.textSetText != nil && e.annotAppendObj != nil &&
		e.objSetFill != nil && e.objTransform != nil && e.objDestroy != nil {
		font, err := e.loadCachedTextFont(doc, fontData)
		if err != nil {
			return err
		}
		if font != 0 {
			e.appendFreeTextContent(doc, annot, tr, spec, pdfR, font, size)
			return nil
		}
	}
	if e.annotSetAP != nil {
		e.annotSetAP(annot, annotAPNormal, nil)
	}
	return nil
}

func (e *Engine) appendFreeTextContent(doc *Document, annot uintptr, tr PageTransform, spec Annotation, pdfR pdfRect, font uintptr, size float32) {
	leading := size * 1.25
	pad := float32(4)
	lines := e.wrapTextLines(doc, font, size, normalizeNewlines(spec.Contents), spec.Rect.W-2*pad)
	needH := float32(max(1, len(lines)))*leading + 2*pad
	if needH > spec.Rect.H {
		pageH := tr.DisplaySize().Height
		if pageH > 0 {
			needH = min(needH, max(spec.Rect.H, pageH-spec.Rect.Y))
		}
		spec.Rect.H = needH
		pdfR = tr.RectToPDF(spec.Rect)
		e.annotSetRect(annot, &pdfR)
	}
	appended := 0
	if spec.HasInterior && spec.Interior.A > 0 && e.createRectObj != nil && e.pathDrawMode != nil {
		bg := e.createRectObj(pdfR.left, pdfR.bottom, pdfR.right-pdfR.left, pdfR.top-pdfR.bottom)
		if bg != 0 {
			e.objSetFill(bg, uint32(spec.Interior.R), uint32(spec.Interior.G), uint32(spec.Interior.B), uint32(spec.Interior.A))
			e.pathDrawMode(bg, pathFillAlternate, 0)
			if e.annotAppendObj(annot, bg) == 0 {
				e.objDestroy(bg)
			} else {
				appended++
			}
		}
	}
	for lineIdx, line := range lines {
		if line == "" {
			continue
		}
		obj := e.createTextObj(doc.handle, font, size)
		if obj == 0 {
			continue
		}
		u16 := encodeUTF16(line)
		e.textSetText(obj, &u16[0])
		e.objSetFill(obj, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
		baseline := PagePoint{X: spec.Rect.X + pad, Y: spec.Rect.Y + pad + size + float32(lineIdx)*leading}
		px, py := tr.PageToPDF(baseline)
		e.transformForPageRotation(obj, tr.Rotation, float64(px), float64(py))
		if e.annotAppendObj(annot, obj) == 0 {
			e.objDestroy(obj)
		} else {
			appended++
		}
	}
	// If the text box is completely empty and unfilled, append a transparent rect so
	// PDF viewers do not render a default "Draft" rubber stamp fallback icon.
	if appended == 0 && e.createRectObj != nil && e.pathDrawMode != nil {
		empty := e.createRectObj(pdfR.left, pdfR.bottom, max(float32(1), pdfR.right-pdfR.left), max(float32(1), pdfR.top-pdfR.bottom))
		if empty != 0 {
			e.objSetFill(empty, 0, 0, 0, 0)
			e.pathDrawMode(empty, pathFillNone, 0)
			if e.annotAppendObj(annot, empty) == 0 {
				e.objDestroy(empty)
			}
		}
	}
}

func formatPDFDate(t time.Time) string {
	return t.UTC().Format("D:20060102150405Z00'00'")
}

func boundingRectFromSpec(spec Annotation) PageRect {
	if len(spec.Quads) > 0 {
		minX, minY := spec.Quads[0][0].X, spec.Quads[0][0].Y
		maxX, maxY := minX, minY
		for _, q := range spec.Quads {
			for _, p := range q {
				minX, minY = min(minX, p.X), min(minY, p.Y)
				maxX, maxY = max(maxX, p.X), max(maxY, p.Y)
			}
		}
		return PageRect{X: minX, Y: minY, W: max(1, maxX-minX), H: max(1, maxY-minY)}
	}
	if len(spec.Strokes) > 0 {
		var set bool
		var minX, minY, maxX, maxY float32
		for _, s := range spec.Strokes {
			for _, p := range s {
				if !set {
					minX, minY, maxX, maxY, set = p.X, p.Y, p.X, p.Y, true
				} else {
					minX, minY = min(minX, p.X), min(minY, p.Y)
					maxX, maxY = max(maxX, p.X), max(maxY, p.Y)
				}
			}
		}
		if set {
			pad := max(float32(2), spec.StrokeWidth)
			return PageRect{X: minX - pad, Y: minY - pad, W: max(1, maxX-minX) + 2*pad, H: max(1, maxY-minY) + 2*pad}
		}
	}
	if spec.HasLine {
		pad := max(float32(4), spec.StrokeWidth*2)
		if spec.Arrow {
			pad = max(float32(10), spec.StrokeWidth*4)
		}
		x0, x1 := min(spec.LineStart.X, spec.LineEnd.X), max(spec.LineStart.X, spec.LineEnd.X)
		y0, y1 := min(spec.LineStart.Y, spec.LineEnd.Y), max(spec.LineStart.Y, spec.LineEnd.Y)
		return PageRect{X: x0 - pad, Y: y0 - pad, W: max(1, x1-x0) + 2*pad, H: max(1, y1-y0) + 2*pad}
	}
	return PageRect{X: 0, Y: 0, W: 20, H: 20}
}

// buildTextNoteAP writes a normal appearance stream for /Subtype /Text sticky
// notes that fills spec.Rect proportionally. Writing /AP explicitly prevents
// PDFium's fallback generator from shrinking /Rect to 20x20 on first render.
func buildTextNoteAP(tr PageTransform, spec Annotation) string {
	c := spec.Color
	if c.A == 0 {
		c = RGBA{R: 255, G: 204, B: 0, A: 255}
	}
	lw := max(float32(0.5), min(spec.Rect.W, spec.Rect.H)/20)
	pt := func(u, t float32) (float32, float32) {
		return tr.PageToPDF(PagePoint{
			X: spec.Rect.X + u*spec.Rect.W,
			Y: spec.Rect.Y + t*spec.Rect.H,
		})
	}
	var b strings.Builder
	b.WriteString("q\n")
	fmt.Fprintf(&b, "%.3f %.3f %.3f rg\n", float32(c.R)/255, float32(c.G)/255, float32(c.B)/255)
	b.WriteString("0 0 0 RG\n")
	fmt.Fprintf(&b, "%.3f w\n", lw)
	x0, y0 := pt(0.025, 0.775)
	fmt.Fprintf(&b, "%.3f %.3f m\n", x0, y0)
	for _, v := range [][2]float32{
		{0.025, 0.025},
		{0.975, 0.025},
		{0.975, 0.775},
		{0.425, 0.775},
		{0.325, 0.975},
		{0.225, 0.775},
	} {
		px, py := pt(v[0], v[1])
		fmt.Fprintf(&b, "%.3f %.3f l\n", px, py)
	}
	b.WriteString("h B\n")
	for _, ty := range [3]float32{0.2125, 0.40, 0.5875} {
		lx0, ly0 := pt(0.125, ty)
		lx1, ly1 := pt(0.875, ty)
		fmt.Fprintf(&b, "%.3f %.3f m %.3f %.3f l\n", lx0, ly0, lx1, ly1)
	}
	b.WriteString("S\nQ\n")
	return b.String()
}

// buildSquareAP builds a standalone /AP/N stream for native /Square annotations.
// Annotation opacity is carried via /CA set by FPDFAnnot_SetColor (FPDFAnnot_SetAP
// does not attach a custom /ExtGState dictionary, so /GS gs must not be emitted).
func buildSquareAP(r pdfRect, spec Annotation) string {
	w := max(float32(0), r.right-r.left)
	h := max(float32(0), r.top-r.bottom)
	lw := max(float32(1), spec.StrokeWidth)
	inset := lw / 2
	rw := max(float32(0.5), w-lw)
	rh := max(float32(0.5), h-lw)
	var b strings.Builder
	b.WriteString("q\n")
	hasStroke := spec.Color.A > 0
	hasFill := spec.HasInterior && spec.Interior.A > 0
	if hasStroke {
		fmt.Fprintf(&b, "%.3f w\n", lw)
		fmt.Fprintf(&b, "%.3f %.3f %.3f RG\n", float32(spec.Color.R)/255, float32(spec.Color.G)/255, float32(spec.Color.B)/255)
	}
	if hasFill {
		fmt.Fprintf(&b, "%.3f %.3f %.3f rg\n", float32(spec.Interior.R)/255, float32(spec.Interior.G)/255, float32(spec.Interior.B)/255)
	}
	switch {
	case hasFill && hasStroke:
		fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f re B\n", r.left+inset, r.bottom+inset, rw, rh)
	case hasFill:
		fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f re f\n", r.left, r.bottom, max(float32(0.5), w), max(float32(0.5), h))
	case hasStroke:
		fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f re S\n", r.left+inset, r.bottom+inset, rw, rh)
	}
	b.WriteString("Q\n")
	return b.String()
}

// buildCircleAP builds a standalone /AP/N stream for native /Circle annotations.
func buildCircleAP(r pdfRect, spec Annotation) string {
	lw := max(float32(1), spec.StrokeWidth)
	cx, cy := (r.left+r.right)/2, (r.bottom+r.top)/2
	rx := max(float32(0.5), (r.right-r.left-lw)/2)
	ry := max(float32(0.5), (r.top-r.bottom-lw)/2)
	const k = float32(0.55228475)
	kx, ky := rx*k, ry*k
	var b strings.Builder
	b.WriteString("q\n")
	hasStroke := spec.Color.A > 0
	hasFill := spec.HasInterior && spec.Interior.A > 0
	if hasStroke {
		fmt.Fprintf(&b, "%.3f w\n", lw)
		fmt.Fprintf(&b, "%.3f %.3f %.3f RG\n", float32(spec.Color.R)/255, float32(spec.Color.G)/255, float32(spec.Color.B)/255)
	}
	if hasFill {
		fmt.Fprintf(&b, "%.3f %.3f %.3f rg\n", float32(spec.Interior.R)/255, float32(spec.Interior.G)/255, float32(spec.Interior.B)/255)
	}
	fmt.Fprintf(&b, "%.3f %.3f m\n", cx+rx, cy)
	fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f %.3f %.3f c\n", cx+rx, cy+ky, cx+kx, cy+ry, cx, cy+ry)
	fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f %.3f %.3f c\n", cx-kx, cy+ry, cx-rx, cy+ky, cx-rx, cy)
	fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f %.3f %.3f c\n", cx-rx, cy-ky, cx-kx, cy-ry, cx, cy-ry)
	fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f %.3f %.3f c h\n", cx+kx, cy-ry, cx+rx, cy-ky, cx+rx, cy)
	switch {
	case hasFill && hasStroke:
		b.WriteString("B\n")
	case hasFill:
		b.WriteString("f\n")
	case hasStroke:
		b.WriteString("S\n")
	}
	b.WriteString("Q\n")
	return b.String()
}

func parseDAFontSize(da string) float32 {
	var prev string
	for tok := range strings.FieldsSeq(da) {
		if tok == "Tf" && prev != "" {
			var size float32
			if _, err := fmt.Sscanf(prev, "%f", &size); err == nil && size > 0 {
				return size
			}
		}
		prev = tok
	}
	return 0
}

func parseFourFloats(raw string) (x0, y0, x1, y1 float32, ok bool) {
	if n, err := fmt.Sscanf(raw, "%f,%f,%f,%f", &x0, &y0, &x1, &y1); err != nil || n != 4 {
		return 0, 0, 0, 0, false
	}
	return x0, y0, x1, y1, true
}

func formatAnnotColors(color, interior RGBA, hasInterior bool) string {
	if hasInterior {
		return fmt.Sprintf("%d,%d,%d,%d;%d,%d,%d,%d",
			color.R, color.G, color.B, color.A,
			interior.R, interior.G, interior.B, interior.A)
	}
	return fmt.Sprintf("%d,%d,%d,%d", color.R, color.G, color.B, color.A)
}

func parseAnnotColors(raw string, color, interior *RGBA, hasInterior *bool) bool {
	if raw == "" {
		return false
	}
	strokePart, fillPart, hasFill := strings.Cut(raw, ";")
	var r, g, b, a uint8
	if n, err := fmt.Sscanf(strokePart, "%d,%d,%d,%d", &r, &g, &b, &a); err != nil || n != 4 {
		return false
	}
	*color = RGBA{R: r, G: g, B: b, A: a}
	if hasFill {
		var ir, ig, ib, ia uint8
		if n, err := fmt.Sscanf(fillPart, "%d,%d,%d,%d", &ir, &ig, &ib, &ia); err == nil && n == 4 {
			*interior = RGBA{R: ir, G: ig, B: ib, A: ia}
			*hasInterior = true
		}
	}
	return true
}

func parseFloatString(raw string) float32 {
	var v float32
	if _, err := fmt.Sscanf(raw, "%f", &v); err != nil {
		return 0
	}
	return v
}
