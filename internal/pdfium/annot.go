package pdfium

import (
	"context"
	"fmt"
	"image"
	"math"
	"strings"
	"unicode/utf16"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// AnnotationSubtype maps to PDFium's FPDF_ANNOT_* constants.
type AnnotationSubtype int32

const (
	AnnotUnknown   AnnotationSubtype = 0
	AnnotText      AnnotationSubtype = 1 // Sticky note
	AnnotLink      AnnotationSubtype = 2
	AnnotFreeText  AnnotationSubtype = 3
	AnnotLine      AnnotationSubtype = 4
	AnnotSquare    AnnotationSubtype = 5
	AnnotHighlight AnnotationSubtype = 9
	AnnotUnderline AnnotationSubtype = 10
	AnnotStrikeout AnnotationSubtype = 12
	AnnotStamp     AnnotationSubtype = 13
	AnnotInk       AnnotationSubtype = 15
	AnnotWidget    AnnotationSubtype = 20
)

const (
	annotColorStroke   int32 = 0 // FPDF_ANNOT_COLORTYPE_Color
	annotColorInterior int32 = 1 // FPDF_ANNOT_COLORTYPE_InteriorColor
	annotFlagHidden    int32 = 2 // FPDF_ANNOT_FLAG_HIDDEN
	annotFlagPrint     int32 = 4 // FPDF_ANNOT_FLAG_PRINT
	annotAPNormal      int32 = 0 // FPDF_ANNOT_APPEARANCEMODE_NORMAL
	pathFillNone       int32 = 0
	pathFillAlternate  int32 = 1
	fontTrueType       int32 = 2
)

type pdfPoint struct{ x, y float32 }
type pdfQuadPoints struct{ x1, y1, x2, y2, x3, y3, x4, y4 float32 }

// RGBA holds an 8-bit sRGBA color.
type RGBA struct{ R, G, B, A uint8 }

// Annotation describes a PDF annotation in displayed page coordinates.
type Annotation struct {
	ID          string
	Page        int // 0-based
	Subtype     AnnotationSubtype
	Rect        PageRect
	Color       RGBA
	Interior    RGBA
	HasInterior bool
	StrokeWidth float32
	FontSize    float32
	FontFamily  string
	Contents    string
	Quads       []PageQuad
	Strokes     [][]PagePoint
	LineStart   PagePoint
	LineEnd     PagePoint
	HasLine     bool
	Arrow       bool
	Editable    bool
}

// FontResolver optionally returns TTF/OTF bytes for Unicode/CJK text rendering.
type FontResolver func(family, sample string) ([]byte, error)

// ListAnnotations reads editable and display annotations on a 0-based page.
func (e *Engine) ListAnnotations(ctx context.Context, doc *Document, pageIndex int) ([]Annotation, error) {
	if doc == nil || doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil || e.annotSubtype == nil || e.annotGetRect == nil {
		return nil, fmt.Errorf("%w: PDFium annotations unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	list, err := e.listAnnotationsLocked(ctx, doc, pageIndex)
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return list, err
}

func (e *Engine) listAnnotationsLocked(ctx context.Context, doc *Document, pageIndex int) ([]Annotation, error) {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return nil, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(ctx.Err() == nil) }()

	tr := e.pageTransform(doc, page, pageIndex)
	count := int(e.getAnnotCount(page))
	out := make([]Annotation, 0, count)
	for i := range count {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		a := e.readAnnot(annot, tr, pageIndex, i)
		e.closeAnnot(annot)
		if a.Subtype == AnnotLink || a.Subtype == AnnotWidget || a.Subtype == AnnotUnknown {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (e *Engine) readAnnot(annot uintptr, tr PageTransform, pageIndex, index int) Annotation {
	a := Annotation{
		Page:    pageIndex,
		Subtype: AnnotationSubtype(e.annotSubtype(annot)),
	}
	a.ID = e.annotString(annot, "NM")
	if a.ID == "" {
		a.ID = fmt.Sprintf("pdf:%d:%d", pageIndex, index)
	}
	var rect pdfRect
	if e.annotGetRect(annot, &rect) != 0 {
		a.Rect = tr.PDFToRect(rect)
	}
	if !parseAnnotColors(e.annotString(annot, "mygo_color"), &a.Color, &a.Interior, &a.HasInterior) && e.annotGetColor != nil {
		var r, g, b, alpha uint32
		if e.annotGetColor(annot, annotColorStroke, &r, &g, &b, &alpha) != 0 {
			a.Color = RGBA{uint8(r), uint8(g), uint8(b), uint8(alpha)}
		}
		if e.annotGetColor(annot, annotColorInterior, &r, &g, &b, &alpha) != 0 {
			a.Interior = RGBA{uint8(r), uint8(g), uint8(b), uint8(alpha)}
			a.HasInterior = true
		}
	}
	var hr, vr, width float32
	if e.annotGetBorder != nil && e.annotGetBorder(annot, &hr, &vr, &width) != 0 {
		a.StrokeWidth = width
	}
	a.Contents = e.annotString(annot, "Contents")
	a.Editable = isEditableSubtype(a.Subtype)
	e.readAnnotGeometry(annot, tr, &a)
	if a.Subtype == AnnotFreeText {
		a.FontFamily = e.annotString(annot, "mygo_font")
		if da := e.annotString(annot, "DA"); da != "" {
			a.FontSize = parseDAFontSize(da)
		}
	}
	return a
}

func (e *Engine) readAnnotGeometry(annot uintptr, tr PageTransform, a *Annotation) {
	switch a.Subtype {
	case AnnotHighlight, AnnotUnderline, AnnotStrikeout:
		if e.annotCountQuads != nil && e.annotGetQuad != nil {
			n := int(e.annotCountQuads(annot))
			a.Quads = make([]PageQuad, 0, n)
			for i := range n {
				var q pdfQuadPoints
				if e.annotGetQuad(annot, uintptr(i), &q) != 0 {
					a.Quads = append(a.Quads, tr.PDFToQuad(q))
				}
			}
		}
	case AnnotInk:
		if e.annotGetInkCount != nil && e.annotGetInkPath != nil {
			n := int(e.annotGetInkCount(annot))
			a.Strokes = make([][]PagePoint, 0, n)
			for i := range n {
				cnt := int(e.annotGetInkPath(annot, cLong(i), nil, 0))
				if cnt <= 0 {
					continue
				}
				pts := make([]pdfPoint, cnt)
				got := min(cnt, int(e.annotGetInkPath(annot, cLong(i), &pts[0], cLong(cnt))))
				stroke := make([]PagePoint, got)
				for j := range got {
					stroke[j] = tr.PDFToPage(pts[j].x, pts[j].y)
				}
				a.Strokes = append(a.Strokes, stroke)
			}
		}
	case AnnotLine:
		if e.annotGetLine != nil {
			var start, end pdfPoint
			if e.annotGetLine(annot, &start, &end) != 0 {
				a.LineStart = tr.PDFToPage(start.x, start.y)
				a.LineEnd = tr.PDFToPage(end.x, end.y)
				a.HasLine = true
			}
		}
	case AnnotStamp:
		switch e.annotString(annot, "Subj") {
		case "mygo-arrow":
			a.Arrow = true
			if x0, y0, x1, y1, ok := parseFourFloats(e.annotString(annot, "mygo_line_pdf")); ok {
				a.LineStart = tr.PDFToPage(x0, y0)
				a.LineEnd = tr.PDFToPage(x1, y1)
				a.HasLine = true
			} else if x0, y0, x1, y1, ok := parseFourFloats(e.annotString(annot, "mygo_line")); ok {
				a.LineStart = PagePoint{X: x0, Y: y0}
				a.LineEnd = PagePoint{X: x1, Y: y1}
				a.HasLine = true
			}
			if a.StrokeWidth <= 0 {
				a.StrokeWidth = parseFloatString(e.annotString(annot, "mygo_width"))
			}
		case "mygo-textbox":
			a.Subtype = AnnotFreeText
		}
	}
}

func isEditableSubtype(st AnnotationSubtype) bool {
	switch st {
	case AnnotText, AnnotFreeText, AnnotLine, AnnotSquare,
		AnnotHighlight, AnnotUnderline, AnnotStrikeout, AnnotStamp, AnnotInk:
		return true
	default:
		return false
	}
}

// AddAnnotation creates a new annotation on pageIndex and returns its stored ID.
func (e *Engine) AddAnnotation(ctx context.Context, doc *Document, pageIndex int, spec Annotation, resolver FontResolver) error {
	if err := e.checkAnnotEdit(doc, pageIndex); err != nil {
		return err
	}
	var fontData []byte
	if spec.Subtype == AnnotFreeText {
		fontData = resolveFontBytes(spec.FontFamily, spec.Contents, resolver)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.addAnnotationLocked(doc, pageIndex, spec, fontData)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) addAnnotationLocked(doc *Document, pageIndex int, spec Annotation, fontData []byte) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	tr := e.pageTransform(doc, page, pageIndex)
	subtype := spec.Subtype
	if spec.Arrow || (subtype == AnnotFreeText && e.annotObjSupported != nil && e.annotObjSupported(int32(AnnotStamp)) != 0) {
		// Store arrows and text boxes as object-backed Stamp annotations so vector
		// arrowheads and embedded/Unicode text render identically across PDFium,
		// Preview, and browser viewers, and flatten cleanly.
		subtype = AnnotStamp
	}
	createdIdx := e.getAnnotCount(page)
	annot := e.createAnnot(page, int32(subtype))
	if annot == 0 {
		return fmt.Errorf("PDFium cannot create annotation subtype %d", subtype)
	}

	if err := e.populateAnnot(doc, annot, tr, spec, subtype, fontData); err != nil {
		e.closeAnnot(annot)
		e.removeAnnot(page, createdIdx)
		return err
	}
	if e.annotSetFlags != nil {
		e.annotSetFlags(annot, annotFlagPrint)
	}
	e.closeAnnot(annot)
	if e.generateContent != nil {
		e.generateContent(page)
	}
	return nil
}

// UpdateAnnotation updates an existing annotation identified by its /NM ID.
func (e *Engine) UpdateAnnotation(ctx context.Context, doc *Document, pageIndex int, spec Annotation, resolver FontResolver) error {
	if err := e.checkAnnotEdit(doc, pageIndex); err != nil {
		return err
	}
	var fontData []byte
	if spec.Subtype == AnnotFreeText {
		fontData = resolveFontBytes(spec.FontFamily, spec.Contents, resolver)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.updateAnnotationLocked(doc, pageIndex, spec, fontData)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) updateAnnotationLocked(doc *Document, pageIndex int, spec Annotation, fontData []byte) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	tr := e.pageTransform(doc, page, pageIndex)
	annot, idx := e.findAnnotByID(page, pageIndex, spec.ID)
	if idx < 0 {
		return fmt.Errorf("%w: annotation %q", ErrNotFound, spec.ID)
	}
	defer e.closeAnnot(annot)

	subtype := AnnotationSubtype(e.annotSubtype(annot))
	if err := e.populateAnnot(doc, annot, tr, spec, subtype, fontData); err != nil {
		return err
	}
	if e.generateContent != nil {
		e.generateContent(page)
	}
	return nil
}

// RenderWithoutAnnotation renders a page with one annotation temporarily marked
// Hidden while holding the native lock continuously (non-progressive) so no
// concurrent caller can observe the temporary flag or freed handle.
func (e *Engine) RenderWithoutAnnotation(ctx context.Context, doc *Document, key render.Key, annotID string) (pixels *image.RGBA, err error) {
	if doc == nil || doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if key.Page < 0 || key.Page >= len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, key.Page+1)
	}
	if !acquireRenderSlot(ctx, false) {
		return nil, ctx.Err()
	}
	defer releaseRenderSlot(false)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			pixels, err = nil, readErr
		}
	}()
	page, releasePage := e.acquirePage(doc, key.Page)
	if page == 0 {
		return nil, fmt.Errorf("cannot read PDF page %d", key.Page+1)
	}
	defer func() {
		releasePage(err == nil && ctx.Err() == nil && (doc.source == nil || doc.source.err == nil))
	}()
	if annotID != "" && e.annotSetFlags != nil && e.getAnnotCount != nil && e.getAnnot != nil && e.closeAnnot != nil {
		if annot, idx := e.findAnnotByID(page, key.Page, annotID); idx >= 0 {
			oldFlags := annotFlagPrint
			if e.annotGetFlags != nil {
				oldFlags = e.annotGetFlags(annot)
			}
			e.annotSetFlags(annot, oldFlags|annotFlagHidden)
			defer func() {
				e.annotSetFlags(annot, oldFlags)
				e.closeAnnot(annot)
			}()
		}
	}
	return e.drawPage(ctx, doc, page, key, false, false)
}

// DeleteAnnotation removes the annotation identified by id on pageIndex.
func (e *Engine) DeleteAnnotation(ctx context.Context, doc *Document, pageIndex int, id string) error {
	if err := e.checkAnnotEdit(doc, pageIndex); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.deleteAnnotationLocked(doc, pageIndex, id)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) deleteAnnotationLocked(doc *Document, pageIndex int, id string) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	annot, idx := e.findAnnotByID(page, pageIndex, id)
	if idx < 0 {
		return fmt.Errorf("%w: annotation %q", ErrNotFound, id)
	}
	e.closeAnnot(annot)
	if e.removeAnnot(page, int32(idx)) == 0 {
		return fmt.Errorf("PDFium failed to remove annotation %q", id)
	}
	if e.generateContent != nil {
		e.generateContent(page)
	}
	return nil
}

func (e *Engine) checkAnnotEdit(doc *Document, pageIndex int) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanAnnotate() {
		return ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if e.createAnnot == nil || e.removeAnnot == nil || e.closeAnnot == nil || e.annotSetRect == nil ||
		e.getAnnotCount == nil || e.getAnnot == nil || e.annotSubtype == nil || e.annotGetRect == nil {
		return fmt.Errorf("%w: PDFium annotation editing unavailable", ErrUnsupported)
	}
	return nil
}

func (e *Engine) populateAnnot(doc *Document, annot uintptr, tr PageTransform, spec Annotation, subtype AnnotationSubtype, fontData []byte) error {
	if spec.ID != "" {
		e.setAnnotString(annot, "NM", spec.ID)
	}
	rect := spec.Rect
	if rect.W <= 0 || rect.H <= 0 {
		rect = boundingRectFromSpec(spec)
	}
	pdfR := tr.RectToPDF(rect)
	if e.annotSetRect(annot, &pdfR) == 0 {
		return fmt.Errorf("PDFium failed to set annotation rect")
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
		// Write stroke color after interior color so /CA reflects the primary color's
		// alpha (never pass alpha=0 for interior, which would zero /CA on the whole annot).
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
	return e.populateAnnotGeometry(doc, annot, tr, spec, subtype, pdfR, fontData)
}

func (e *Engine) populateAnnotGeometry(doc *Document, annot uintptr, tr PageTransform, spec Annotation, subtype AnnotationSubtype, pdfR pdfRect, fontData []byte) error {
	switch subtype {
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
		// Clear custom /AP so PDFium regenerates markup appearance from quads and color.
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
			// Explicit /AP ensures Square renders and flattens consistently even when
			// Interior is cleared; /CA from annotSetColor still modulates translucency.
			ap := buildSquareAP(pdfR, spec)
			u16 := encodeUTF16(ap)
			e.annotSetAP(annot, annotAPNormal, &u16[0])
		}
	case AnnotFreeText:
		return e.applyFreeTextAppearance(doc, annot, tr, spec, pdfR, fontData)
	case AnnotStamp:
		if spec.Arrow {
			return e.applyArrowAppearance(annot, tr, spec)
		}
		if spec.Subtype == AnnotFreeText || e.annotString(annot, "Subj") == "mygo-textbox" {
			return e.applyFreeTextAppearance(doc, annot, tr, spec, pdfR, fontData)
		}
	}
	return nil
}

func (e *Engine) applyArrowAppearance(annot uintptr, tr PageTransform, spec Annotation) error {
	e.setAnnotString(annot, "Subj", "mygo-arrow")
	x0, y0 := tr.PageToPDF(spec.LineStart)
	x1, y1 := tr.PageToPDF(spec.LineEnd)
	// Persist PDF user-space endpoints so page rotations and crops keep hit-testing and handles aligned.
	e.setAnnotString(annot, "mygo_line_pdf", fmt.Sprintf("%.3f,%.3f,%.3f,%.3f", x0, y0, x1, y1))
	width := max(float32(1), spec.StrokeWidth)
	e.setAnnotString(annot, "mygo_width", fmt.Sprintf("%.3f", width))
	e.clearAnnotObjects(annot)
	if e.annotAppendObj == nil || e.createPath == nil || e.pathMoveTo == nil || e.pathLineTo == nil ||
		e.objSetStroke == nil || e.objSetStrokeW == nil || e.pathDrawMode == nil || e.objDestroy == nil {
		return nil
	}
	path := e.createPath(x0, y0)
	if path == 0 {
		return nil
	}
	e.pathLineTo(path, x1, y1)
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
	e.objSetStroke(path, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
	e.objSetStrokeW(path, width)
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
	e.setAnnotString(annot, "DA", fmt.Sprintf("%.3f %.3f %.3f rg /Helv %.2f Tf", r, g, b, size))
	if spec.FontFamily != "" {
		e.setAnnotString(annot, "mygo_font", spec.FontFamily)
	}
	actualSubtype := AnnotationSubtype(e.annotSubtype(annot))
	if actualSubtype == AnnotStamp {
		e.setAnnotString(annot, "Subj", "mygo-textbox")
	}

	if e.annotObjSupported != nil && e.annotObjSupported(int32(actualSubtype)) != 0 &&
		e.createTextObj != nil && e.textSetText != nil && e.annotAppendObj != nil &&
		e.objSetFill != nil && e.objTransform != nil && e.objDestroy != nil && e.closeFont != nil {
		e.clearAnnotObjects(annot)
		font := e.loadTextFont(doc, fontData)
		if font != 0 {
			defer e.closeFont(font)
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
	lines := e.wrapTextLines(doc, font, size, spec.Contents, spec.Rect.W-2*pad)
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
	if spec.HasInterior && spec.Interior.A > 0 && e.createRectObj != nil && e.pathDrawMode != nil {
		bg := e.createRectObj(pdfR.left, pdfR.bottom, pdfR.right-pdfR.left, pdfR.top-pdfR.bottom)
		if bg != 0 {
			e.objSetFill(bg, uint32(spec.Interior.R), uint32(spec.Interior.G), uint32(spec.Interior.B), uint32(spec.Interior.A))
			e.pathDrawMode(bg, pathFillAlternate, 0)
			if e.annotAppendObj(annot, bg) == 0 {
				e.objDestroy(bg)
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
		}
	}
}

func (e *Engine) wrapTextLines(doc *Document, font uintptr, size float32, text string, maxW float32) []string {
	var out []string
	if maxW <= size || e.objectBounds == nil || e.objDestroy == nil {
		for line := range strings.SplitSeq(text, "\n") {
			out = append(out, line)
		}
		return out
	}
	probe := e.createTextObj(doc.handle, font, size)
	if probe == 0 {
		for line := range strings.SplitSeq(text, "\n") {
			out = append(out, line)
		}
		return out
	}
	defer e.objDestroy(probe)

	measure := func(s string) float32 {
		if s == "" {
			return 0
		}
		u16 := encodeUTF16(s)
		e.textSetText(probe, &u16[0])
		var l, b, r, t float32
		if e.objectBounds(probe, &l, &b, &r, &t) == 0 {
			return 0
		}
		return r - l
	}

	for para := range strings.SplitSeq(text, "\n") {
		if para == "" || measure(para) <= maxW {
			out = append(out, para)
			continue
		}
		out = append(out, wrapParagraph(para, maxW, measure)...)
	}
	return out
}

func wrapParagraph(para string, maxW float32, measure func(string) float32) []string {
	runes := []rune(para)
	var lines []string
	start := 0
	for start < len(runes) {
		// Binary search the longest prefix runes[start:end] fitting within maxW.
		lo, hi := start+1, len(runes)
		best := lo
		for lo <= hi {
			mid := lo + (hi-lo)/2
			if measure(string(runes[start:mid])) <= maxW {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if best < len(runes) {
			// Prefer breaking at the last whitespace within the line for Latin words.
			if cut := lastSpaceBreak(runes[start:best]); cut > 0 {
				lines = append(lines, strings.TrimRight(string(runes[start:start+cut]), " \t"))
				start += cut
				for start < len(runes) && (runes[start] == ' ' || runes[start] == '\t') {
					start++
				}
				continue
			}
		}
		lines = append(lines, string(runes[start:best]))
		start = best
	}
	return lines
}

func lastSpaceBreak(runes []rune) int {
	for i := len(runes) - 1; i > 0; i-- {
		if runes[i] == ' ' || runes[i] == '\t' {
			return i
		}
	}
	return 0
}

func (e *Engine) transformForPageRotation(obj uintptr, rotation int, px, py float64) {
	switch rotation & 3 {
	case 1:
		e.objTransform(obj, 0, 1, -1, 0, px, py)
	case 2:
		e.objTransform(obj, -1, 0, 0, -1, px, py)
	case 3:
		e.objTransform(obj, 0, -1, 1, 0, px, py)
	default:
		e.objTransform(obj, 1, 0, 0, 1, px, py)
	}
}

// resolveFontBytes runs the host FontResolver outside mu so disk I/O never blocks PDFium.
func resolveFontBytes(family, sample string, resolver FontResolver) []byte {
	if resolver == nil || (family == "" && !hasNonASCII(sample)) {
		return nil
	}
	data, err := resolver(family, sample)
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

func (e *Engine) loadTextFont(doc *Document, fontData []byte) uintptr {
	if len(fontData) > 0 && e.loadFont != nil {
		if font := e.loadFont(doc.handle, &fontData[0], uint32(len(fontData)), fontTrueType, 1); font != 0 {
			return font
		}
	}
	if e.loadStandardFont != nil {
		name := cString("Helvetica")
		return e.loadStandardFont(doc.handle, &name[0])
	}
	return 0
}

func (e *Engine) clearAnnotObjects(annot uintptr) {
	if e.annotObjCount == nil || e.annotRemoveObj == nil {
		return
	}
	for n := e.annotObjCount(annot); n > 0; n-- {
		e.annotRemoveObj(annot, n-1)
	}
}

func (e *Engine) findAnnotByID(page uintptr, pageIndex int, id string) (uintptr, int) {
	count := int(e.getAnnotCount(page))
	for i := range count {
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		nm := e.annotString(annot, "NM")
		if nm == "" {
			nm = fmt.Sprintf("pdf:%d:%d", pageIndex, i)
		}
		if nm == id {
			return annot, i
		}
		e.closeAnnot(annot)
	}
	return 0, -1
}

func readUTF16String(query func(*uint16, cLong) cLong) string {
	n := query(nil, 0)
	if n <= 2 {
		return ""
	}
	buf := make([]uint16, n/2)
	query(&buf[0], n)
	return utf16Text(buf)
}

func (e *Engine) annotString(annot uintptr, key string) string {
	if e.annotGetString == nil {
		return ""
	}
	k := cString(key)
	return readUTF16String(func(buf *uint16, n cLong) cLong {
		return e.annotGetString(annot, &k[0], buf, n)
	})
}

func (e *Engine) setAnnotString(annot uintptr, key, value string) {
	if e.annotSetString == nil {
		return
	}
	k := cString(key)
	v := encodeUTF16(value)
	e.annotSetString(annot, &k[0], &v[0])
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
		pad := max(float32(10), spec.StrokeWidth*4)
		x0, x1 := min(spec.LineStart.X, spec.LineEnd.X), max(spec.LineStart.X, spec.LineEnd.X)
		y0, y1 := min(spec.LineStart.Y, spec.LineEnd.Y), max(spec.LineStart.Y, spec.LineEnd.Y)
		return PageRect{X: x0 - pad, Y: y0 - pad, W: (x1 - x0) + 2*pad, H: (y1 - y0) + 2*pad}
	}
	return PageRect{X: 0, Y: 0, W: 24, H: 24}
}

func buildSquareAP(r pdfRect, spec Annotation) string {
	w := max(float32(0), r.right-r.left)
	h := max(float32(0), r.top-r.bottom)
	lw := max(float32(1), spec.StrokeWidth)
	inset := lw / 2
	rw := max(float32(0.5), w-lw)
	rh := max(float32(0.5), h-lw)
	var b strings.Builder
	b.WriteString("q\n")
	fmt.Fprintf(&b, "%.3f w\n", lw)
	fmt.Fprintf(&b, "%.3f %.3f %.3f RG\n", float32(spec.Color.R)/255, float32(spec.Color.G)/255, float32(spec.Color.B)/255)
	if spec.HasInterior && spec.Interior.A > 0 {
		fmt.Fprintf(&b, "%.3f %.3f %.3f rg\n", float32(spec.Interior.R)/255, float32(spec.Interior.G)/255, float32(spec.Interior.B)/255)
		fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f re B\n", r.left+inset, r.bottom+inset, rw, rh)
	} else {
		fmt.Fprintf(&b, "%.3f %.3f %.3f %.3f re S\n", r.left+inset, r.bottom+inset, rw, rh)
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

func cString(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func encodeUTF16(s string) []uint16 {
	u := utf16.Encode([]rune(s))
	return append(u, 0)
}

func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}
