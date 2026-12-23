package pdfium

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"math"
	"strings"
	"time"
	"unicode"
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
	AnnotCircle    AnnotationSubtype = 6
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
	IsImage     bool
	Image       image.Image
	ImageData   []byte
	Editable    bool
}

// FontResolver optionally returns standalone TrueType (.ttf) font bytes for
// Unicode/CJK text rendering. Returning a non-nil error fails the text operation.
type FontResolver func(family, sample string) ([]byte, error)

// ListAnnotations reads editable and display annotations on a 0-based page.
func (e *Engine) ListAnnotations(ctx context.Context, doc *Document, pageIndex int) (list []Annotation, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil || e.annotSubtype == nil || e.annotGetRect == nil {
		return nil, fmt.Errorf("%w: PDFium annotations unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			list, err = nil, readErr
		}
	}()
	return e.listAnnotationsLocked(ctx, doc, pageIndex)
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
			a.Subtype = AnnotLine
			a.Arrow = true
			e.readStampLine(annot, tr, a)
		case "mygo-line":
			a.Subtype = AnnotLine
			a.Arrow = false
			e.readStampLine(annot, tr, a)
		case "mygo-rect":
			a.Subtype = AnnotSquare
			if a.StrokeWidth <= 0 {
				a.StrokeWidth = parseFloatString(e.annotString(annot, "mygo_width"))
			}
		case "mygo-circle":
			a.Subtype = AnnotCircle
			if a.StrokeWidth <= 0 {
				a.StrokeWidth = parseFloatString(e.annotString(annot, "mygo_width"))
			}
		case "mygo-textbox":
			a.Subtype = AnnotFreeText
		case "mygo-image":
			a.IsImage = true
		}
	}
}

func (e *Engine) readStampLine(annot uintptr, tr PageTransform, a *Annotation) {
	if x0, y0, x1, y1, ok := parseFourFloats(e.annotString(annot, "mygo_line_pdf")); ok {
		a.LineStart = tr.PDFToPage(x0, y0)
		a.LineEnd = tr.PDFToPage(x1, y1)
		a.HasLine = true
	}
	if a.StrokeWidth <= 0 {
		a.StrokeWidth = parseFloatString(e.annotString(annot, "mygo_width"))
	}
}

func isEditableSubtype(st AnnotationSubtype) bool {
	switch st {
	case AnnotText, AnnotFreeText, AnnotLine, AnnotSquare, AnnotCircle,
		AnnotHighlight, AnnotUnderline, AnnotStrikeout, AnnotStamp, AnnotInk:
		return true
	default:
		return false
	}
}

// AddAnnotation creates a new annotation on pageIndex and persists its stored ID.
func (e *Engine) AddAnnotation(ctx context.Context, doc *Document, pageIndex int, spec Annotation, resolver FontResolver) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	var fontData []byte
	if spec.Subtype == AnnotFreeText {
		if fontData, err = resolveFontBytes(spec.FontFamily, spec.Contents, resolver); err != nil {
			return err
		}
	}
	var prepImg preparedImage
	if spec.IsImage {
		if prepImg, err = e.prepareAnnotImage(spec); err != nil {
			return err
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAnnotEditLocked(doc, pageIndex); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	return e.addAnnotationLocked(doc, pageIndex, spec, fontData, prepImg)
}

func (e *Engine) prepareAnnotImage(spec Annotation) (preparedImage, error) {
	if isJPEGBytes(spec.ImageData) && e.imageLoadJpegInline != nil {
		return preparedImage{jpeg: spec.ImageData}, nil
	}
	if spec.Image == nil {
		return preparedImage{}, fmt.Errorf("image annotation requires an image")
	}
	return prepareImagePixels(spec.Image)
}

func (e *Engine) stampBackedSubtype(spec Annotation) bool {
	if e.annotObjSupported == nil || e.annotObjSupported(int32(AnnotStamp)) == 0 {
		return false
	}
	if spec.IsImage || spec.Arrow || spec.Subtype == AnnotLine || spec.Subtype == AnnotFreeText {
		return true
	}
	// Object-backed Stamp gives Square and Circle true independent stroke & fill alpha
	// (PDFium's FPDFAnnot_SetAP cannot express separate stroke/fill opacity).
	return spec.Subtype == AnnotSquare || spec.Subtype == AnnotCircle
}

func (e *Engine) addAnnotationLocked(doc *Document, pageIndex int, spec Annotation, fontData []byte, prepImg preparedImage) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	tr := e.pageTransform(doc, page, pageIndex)
	subtype := spec.Subtype
	if e.stampBackedSubtype(spec) {
		subtype = AnnotStamp
	}
	createdIdx := e.getAnnotCount(page)
	annot := e.createAnnot(page, int32(subtype))
	if annot == 0 {
		return fmt.Errorf("PDFium cannot create annotation subtype %d", subtype)
	}

	if err := e.populateAnnot(doc, annot, tr, spec, subtype, fontData, prepImg, false); err != nil {
		e.closeAnnot(annot)
		e.removeAnnot(page, createdIdx)
		return err
	}
	if e.annotSetFlags != nil {
		e.annotSetFlags(annot, annotFlagPrint)
	}
	e.closeAnnot(annot)
	return nil
}

// UpdateAnnotation updates an existing annotation identified by its /NM ID.
func (e *Engine) UpdateAnnotation(ctx context.Context, doc *Document, pageIndex int, spec Annotation, resolver FontResolver) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	var fontData []byte
	if spec.Subtype == AnnotFreeText {
		if fontData, err = resolveFontBytes(spec.FontFamily, spec.Contents, resolver); err != nil {
			return err
		}
	}
	var prepImg preparedImage
	if spec.IsImage && (spec.Image != nil || len(spec.ImageData) > 0) {
		if prepImg, err = e.prepareAnnotImage(spec); err != nil {
			return err
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAnnotEditLocked(doc, pageIndex); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	return e.updateAnnotationLocked(doc, pageIndex, spec, fontData, prepImg)
}

func (e *Engine) updateAnnotationLocked(doc *Document, pageIndex int, spec Annotation, fontData []byte, prepImg preparedImage) error {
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
	subtype := AnnotationSubtype(e.annotSubtype(annot))

	// When a text-markup annotation's quad count shrinks, PDFium offers no way to
	// truncate AttachmentPoints; recreate the annotation cleanly to avoid ghost quads.
	if (subtype == AnnotHighlight || subtype == AnnotUnderline || subtype == AnnotStrikeout) &&
		e.annotCountQuads != nil && len(spec.Quads) > 0 && len(spec.Quads) < int(e.annotCountQuads(annot)) {
		flags := annotFlagPrint
		if e.annotGetFlags != nil {
			flags = e.annotGetFlags(annot)
		}
		e.closeAnnot(annot)
		if e.removeAnnot(page, int32(idx)) == 0 {
			return fmt.Errorf("PDFium failed to replace markup annotation %q", spec.ID)
		}
		createdIdx := e.getAnnotCount(page)
		fresh := e.createAnnot(page, int32(subtype))
		if fresh == 0 {
			return fmt.Errorf("PDFium failed to recreate markup annotation %q", spec.ID)
		}
		if err := e.populateAnnot(doc, fresh, tr, spec, subtype, fontData, prepImg, false); err != nil {
			e.closeAnnot(fresh)
			e.removeAnnot(page, createdIdx)
			return err
		}
		if e.annotSetFlags != nil {
			e.annotSetFlags(fresh, flags)
		}
		e.closeAnnot(fresh)
		return nil
	}

	defer e.closeAnnot(annot)
	return e.populateAnnot(doc, annot, tr, spec, subtype, fontData, prepImg, true)
}

// AnnotDragLayers holds the local under-patch (page region without the target
// annotation) and optional transparent sprite (only that annotation) rendered
// by PDFium on the exact pixel grid of key.
type AnnotDragLayers struct {
	Under  *image.RGBA
	Sprite *image.NRGBA
}

// RenderWithoutAnnotation renders a page (or sub-region via key.Tile) with one
// annotation temporarily marked Hidden while holding the native lock continuously.
func (e *Engine) RenderWithoutAnnotation(ctx context.Context, doc *Document, key render.Key, annotID string) (*image.RGBA, error) {
	layers, err := e.RenderAnnotDragLayers(ctx, doc, key, annotID, false)
	if err != nil {
		return nil, err
	}
	return layers.Under, nil
}

// RenderAnnotDragLayers renders key.Region() without annotID (Under) and, when
// wantSprite is true, renders only annotID onto a transparent bitmap (Sprite)
// under one continuous native lock so interactive moves match PDFium pixel-for-pixel.
func (e *Engine) RenderAnnotDragLayers(ctx context.Context, doc *Document, key render.Key, annotID string, wantSprite bool) (layers AnnotDragLayers, err error) {
	if doc == nil {
		return AnnotDragLayers{}, ErrInvalidPDF
	}
	if key.Region().Empty() {
		return AnnotDragLayers{}, nil
	}
	if !acquireRenderSlot(ctx, false) {
		return AnnotDragLayers{}, ctx.Err()
	}
	defer releaseRenderSlot(false)
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return AnnotDragLayers{}, ErrInvalidPDF
	}
	if key.Page < 0 || key.Page >= len(doc.Pages) {
		return AnnotDragLayers{}, fmt.Errorf("%w: %d", ErrInvalidPage, key.Page+1)
	}
	if err = ctx.Err(); err != nil {
		return AnnotDragLayers{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			layers, err = AnnotDragLayers{}, readErr
		}
	}()
	page, releasePage := e.acquirePage(doc, key.Page)
	if page == 0 {
		return AnnotDragLayers{}, fmt.Errorf("cannot read PDF page %d", key.Page+1)
	}
	defer func() {
		releasePage(err == nil && ctx.Err() == nil && (doc.source == nil || doc.source.err == nil))
	}()
	var targetAnnot uintptr
	targetIdx := -1
	if annotID != "" && e.annotSetFlags != nil && e.getAnnotCount != nil && e.getAnnot != nil && e.closeAnnot != nil {
		targetAnnot, targetIdx = e.findAnnotByID(page, key.Page, annotID)
	}
	if wantSprite && targetIdx >= 0 {
		// Render sprite before hiding targetAnnot on doc so imported flags stay visible.
		layers.Sprite = e.renderAnnotSpriteLocked(doc, key, annotID, targetIdx)
	}
	if targetAnnot != 0 {
		oldFlags := annotFlagPrint
		if e.annotGetFlags != nil {
			oldFlags = e.annotGetFlags(targetAnnot)
		}
		e.annotSetFlags(targetAnnot, oldFlags|annotFlagHidden)
		defer func() {
			e.annotSetFlags(targetAnnot, oldFlags)
			e.closeAnnot(targetAnnot)
		}()
	}
	layers.Under, err = e.drawPage(ctx, doc, page, key, false, false)
	if err != nil {
		return AnnotDragLayers{}, err
	}
	return layers, nil
}

func (e *Engine) renderAnnotSpriteLocked(doc *Document, key render.Key, annotID string, targetIdx int) *image.NRGBA {
	if e.createDocument == nil || e.importPagesByIndex == nil || e.pageObjectCount == nil ||
		e.pageObject == nil || e.pageRemoveObj == nil || e.objDestroy == nil ||
		e.getAnnotCount == nil || e.getAnnot == nil || e.annotSetFlags == nil || e.closeAnnot == nil {
		return nil
	}
	scratch := e.createDocument()
	if scratch == 0 {
		return nil
	}
	defer e.closeDocument(scratch)
	idx := int32(key.Page)
	if e.importPagesByIndex(scratch, doc.handle, &idx, 1, 0) == 0 {
		return nil
	}
	sp := e.loadPage(scratch, 0)
	if sp == 0 {
		return nil
	}
	defer e.closePage(sp)
	for i := int(e.pageObjectCount(sp)) - 1; i >= 0; i-- {
		if obj := e.pageObject(sp, int32(i)); obj != 0 {
			if e.pageRemoveObj(sp, obj) != 0 && e.objDestroy != nil {
				e.objDestroy(obj)
			}
		}
	}
	count := int(e.getAnnotCount(sp))
	kept := false
	for i := range count {
		a := e.getAnnot(sp, int32(i))
		if a == 0 {
			continue
		}
		nm := e.annotString(a, "NM")
		keep := !kept && ((nm != "" && nm == annotID) || (nm == "" && i == targetIdx))
		if keep {
			kept = true
		} else {
			flags := annotFlagPrint
			if e.annotGetFlags != nil {
				flags = e.annotGetFlags(a)
			}
			e.annotSetFlags(a, flags|annotFlagHidden)
		}
		e.closeAnnot(a)
	}
	sprite, err := e.renderTransparentPage(sp, key)
	if err != nil {
		return nil
	}
	return sprite
}

// DeleteAnnotation removes the annotation identified by id on pageIndex.
func (e *Engine) DeleteAnnotation(ctx context.Context, doc *Document, pageIndex int, id string) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAnnotEditLocked(doc, pageIndex); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	return e.deleteAnnotationLocked(doc, pageIndex, id)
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
	return nil
}

func (e *Engine) checkAnnotEditLocked(doc *Document, pageIndex int) error {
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

func isSyntheticFallbackID(id string) bool {
	return strings.HasPrefix(id, "pdf:")
}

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
	if spec.FontFamily != "" {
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

func formatPDFDate(t time.Time) string {
	return t.UTC().Format("D:20060102150405Z00'00'")
}

func wrapParagraph(para string, maxW float32, measure func(string) float32) []string {
	runes := []rune(para)
	var lines []string
	start := 0
	for start < len(runes) {
		if start > 0 && measure(string(runes[start:])) <= maxW {
			lines = append(lines, string(runes[start:]))
			break
		}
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
			if isBoundaryAt(runes, best) {
				lines = append(lines, strings.TrimRight(string(runes[start:best]), " \t"))
				start = skipLeadingSpaces(runes, best)
				continue
			}
			if cut := lastBreakIndex(runes[start:best]); cut > 0 {
				lines = append(lines, strings.TrimRight(string(runes[start:start+cut]), " \t"))
				start = skipLeadingSpaces(runes, start+cut)
				continue
			}
		}
		lines = append(lines, string(runes[start:best]))
		start = best
	}
	return lines
}

func isBoundaryAt(runes []rune, idx int) bool {
	if idx <= 0 || idx >= len(runes) {
		return true
	}
	return runes[idx] == ' ' || runes[idx] == '\t' || isCJKBreakRune(runes[idx]) || isCJKBreakRune(runes[idx-1])
}

func skipLeadingSpaces(runes []rune, idx int) int {
	for idx < len(runes) && (runes[idx] == ' ' || runes[idx] == '\t') {
		idx++
	}
	return idx
}

// lastBreakIndex returns the rightmost preferred wrap index within runes,
// accepting whitespace or CJK ideograph boundaries so Latin words stay intact
// without wrapping prematurely before trailing CJK text.
func lastBreakIndex(runes []rune) int {
	for i := len(runes) - 1; i > 0; i-- {
		if runes[i] == ' ' || runes[i] == '\t' || isCJKBreakRune(runes[i]) || isCJKBreakRune(runes[i-1]) {
			return i
		}
	}
	return 0
}

func isCJKBreakRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r)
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
func resolveFontBytes(family, sample string, resolver FontResolver) ([]byte, error) {
	if resolver == nil || (family == "" && !hasNonASCII(sample)) {
		return nil, nil
	}
	data, err := resolver(family, sample)
	if err != nil {
		return nil, fmt.Errorf("resolve font %q: %w", family, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if err := validateTrueTypeFont(data); err != nil {
		return nil, err
	}
	return data, nil
}

// validateTrueTypeFont verifies that data is a standalone TrueType sfnt stream
// compatible with FPDFText_LoadFont(..., FPDF_FONT_TRUETYPE, cid=true).
func validateTrueTypeFont(data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("%w: font data too short", ErrUnsupported)
	}
	tag := binary.BigEndian.Uint32(data[:4])
	switch tag {
	case 0x74746366: // 'ttcf' TrueType Collection (.ttc)
		return fmt.Errorf("%w: TrueType collection (.ttc) fonts are not supported by PDFium; supply a standalone .ttf font", ErrUnsupported)
	case 0x4F54544F: // 'OTTO' CFF-based OpenType (.otf)
		return fmt.Errorf("%w: CFF OpenType (.otf) fonts are not supported by FPDF_FONT_TRUETYPE; supply a standalone .ttf font", ErrUnsupported)
	case 0x00010000, 0x74727565: // TrueType / Apple 'true'
		return nil
	default:
		return fmt.Errorf("%w: unrecognized TrueType font header 0x%08x", ErrUnsupported, tag)
	}
}

// loadCachedTextFont caches loaded FPDF_FONT handles per document so repeated
// FreeText / InsertText edits reuse one embedded font object instead of
// duplicating multi-megabyte CJK fonts on every edit.
func (e *Engine) loadCachedTextFont(doc *Document, fontData []byte) (uintptr, error) {
	var key [32]byte
	if len(fontData) > 0 {
		key = sha256.Sum256(fontData)
	}
	if doc.fonts != nil {
		if cached, ok := doc.fonts[key]; ok && cached != 0 {
			return cached, nil
		}
	}
	var font uintptr
	if len(fontData) > 0 {
		if e.loadFont == nil {
			return 0, fmt.Errorf("%w: FPDFText_LoadFont unavailable", ErrUnsupported)
		}
		font = e.loadFont(doc.handle, &fontData[0], uint32(len(fontData)), fontTrueType, 1)
		if font == 0 {
			return 0, fmt.Errorf("PDFium failed to load TrueType font")
		}
	} else if e.loadStandardFont != nil {
		name := cString("Helvetica")
		font = e.loadStandardFont(doc.handle, &name[0])
		if font == 0 {
			return 0, fmt.Errorf("PDFium failed to load standard Helvetica font")
		}
	} else {
		return 0, fmt.Errorf("%w: PDFium font loading unavailable", ErrUnsupported)
	}
	if doc.fonts == nil {
		doc.fonts = make(map[[32]byte]uintptr)
	}
	doc.fonts[key] = font
	return font, nil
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

func buildSquareAP(r pdfRect, spec Annotation) string {
	w := max(float32(0), r.right-r.left)
	h := max(float32(0), r.top-r.bottom)
	lw := max(float32(1), spec.StrokeWidth)
	inset := lw / 2
	rw := max(float32(0.5), w-lw)
	rh := max(float32(0.5), h-lw)
	var b strings.Builder
	b.WriteString("q\n")
	if spec.Color.A > 0 && spec.Color.A < 255 {
		b.WriteString("/GS gs\n")
	}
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

func buildCircleAP(r pdfRect, spec Annotation) string {
	lw := max(float32(1), spec.StrokeWidth)
	cx, cy := (r.left+r.right)/2, (r.bottom+r.top)/2
	rx := max(float32(0.5), (r.right-r.left-lw)/2)
	ry := max(float32(0.5), (r.top-r.bottom-lw)/2)
	const k = float32(0.55228475)
	kx, ky := rx*k, ry*k
	var b strings.Builder
	b.WriteString("q\n")
	if spec.Color.A > 0 && spec.Color.A < 255 {
		b.WriteString("/GS gs\n")
	}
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
