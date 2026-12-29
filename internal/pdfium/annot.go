package pdfium

import (
	"context"
	"fmt"
	"image"
	"strings"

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
		if readErr := doc.finishRead(); readErr != nil {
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
		a := e.readAnnot(doc, annot, tr, pageIndex, i)
		e.closeAnnot(annot)
		if a.Subtype == AnnotLink || a.Subtype == AnnotWidget || a.Subtype == AnnotUnknown {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (e *Engine) readAnnot(doc *Document, annot uintptr, tr PageTransform, pageIndex, index int) Annotation {
	a := Annotation{
		Page:    pageIndex,
		Subtype: AnnotationSubtype(e.annotSubtype(annot)),
	}
	a.ID = e.annotString(annot, "NM")
	if a.ID == "" {
		a.ID = doc.annotIDForIndex(pageIndex, index)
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
		if readErr := doc.finishRead(); readErr != nil {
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
		if readErr := doc.finishRead(); readErr != nil {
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
	annot, idx := e.findAnnotByID(doc, page, pageIndex, spec.ID)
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
		doc.onAnnotRemoved(pageIndex, idx)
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
		if isSyntheticFallbackID(spec.ID) {
			doc.setAnnotAlias(pageIndex, spec.ID, int(createdIdx))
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
		targetAnnot, targetIdx = e.findAnnotByID(doc, page, key.Page, annotID)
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
		if readErr := doc.finishRead(); readErr != nil {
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

	annot, idx := e.findAnnotByID(doc, page, pageIndex, id)
	if idx < 0 {
		return fmt.Errorf("%w: annotation %q", ErrNotFound, id)
	}
	e.closeAnnot(annot)
	if e.removeAnnot(page, int32(idx)) == 0 {
		return fmt.Errorf("PDFium failed to remove annotation %q", id)
	}
	doc.onAnnotRemoved(pageIndex, idx)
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

// annotIDForIndex returns a session-stable synthetic ID for an annotation lacking
// /NM so deleting one unnamed annotation does not shift IDs of its siblings.
func (doc *Document) annotIDForIndex(pageIndex, annotIdx int) string {
	if doc == nil {
		return fmt.Sprintf("pdf:%d:%d", pageIndex, annotIdx)
	}
	if m := doc.annotAliases[pageIndex]; m != nil {
		for id, idx := range m {
			if idx == annotIdx {
				return id
			}
		}
	}
	candidate := fmt.Sprintf("pdf:%d:%d", pageIndex, annotIdx)
	if m := doc.annotAliases[pageIndex]; m != nil {
		if _, used := m[candidate]; used {
			doc.nextAnnotAlias++
			candidate = fmt.Sprintf("pdf:%d:s%d", pageIndex, doc.nextAnnotAlias)
		}
	}
	doc.setAnnotAlias(pageIndex, candidate, annotIdx)
	return candidate
}

func (doc *Document) setAnnotAlias(pageIndex int, id string, annotIdx int) {
	if doc == nil {
		return
	}
	if doc.annotAliases == nil {
		doc.annotAliases = make(map[int]map[string]int)
	}
	m := doc.annotAliases[pageIndex]
	if m == nil {
		m = make(map[string]int)
		doc.annotAliases[pageIndex] = m
	}
	m[id] = annotIdx
}

func (doc *Document) onAnnotRemoved(pageIndex, removedIdx int) {
	if doc == nil || doc.annotAliases == nil {
		return
	}
	m := doc.annotAliases[pageIndex]
	if m == nil {
		return
	}
	for id, idx := range m {
		if idx == removedIdx {
			delete(m, id)
		} else if idx > removedIdx {
			m[id] = idx - 1
		}
	}
}

func (e *Engine) findAnnotByID(doc *Document, page uintptr, pageIndex int, id string) (uintptr, int) {
	count := int(e.getAnnotCount(page))
	if isSyntheticFallbackID(id) && doc != nil && doc.annotAliases != nil {
		if idx, ok := doc.annotAliases[pageIndex][id]; ok && idx >= 0 && idx < count {
			if annot := e.getAnnot(page, int32(idx)); annot != 0 {
				if e.annotString(annot, "NM") == "" {
					return annot, idx
				}
				e.closeAnnot(annot)
			}
		}
	}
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
