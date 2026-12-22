package pdfium

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"runtime"
	"strings"
	"unsafe"
)

// TextInsertSpec describes static text to insert into a page's content stream.
type TextInsertSpec struct {
	Position   PagePoint // top-left anchor in displayed page points
	Text       string
	FontSize   float32
	FontFamily string
	Color      RGBA
	LineHeight float32 // optional line spacing multiplier; defaults to 1.25
}

// ImageInsertSpec describes a raster image (or transparent handwritten signature)
// to embed into a page's content stream.
type ImageInsertSpec struct {
	Rect  PageRect
	Image image.Image
}

// InsertText inserts one or more lines of text into a 0-based page's content stream.
func (e *Engine) InsertText(ctx context.Context, doc *Document, pageIndex int, spec TextInsertSpec, resolver FontResolver) error {
	if err := e.checkModify(doc); err != nil {
		return err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if spec.Text == "" {
		return nil
	}
	if e.createTextObj == nil || e.textSetText == nil || e.pageInsertObj == nil ||
		e.generateContent == nil || e.closeFont == nil || e.objDestroy == nil ||
		e.objSetFill == nil || e.objTransform == nil {
		return fmt.Errorf("%w: PDFium text object insertion unavailable", ErrUnsupported)
	}
	fontData := resolveFontBytes(spec.FontFamily, spec.Text, resolver)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.insertTextLocked(doc, pageIndex, spec, fontData)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) insertTextLocked(doc *Document, pageIndex int, spec TextInsertSpec, fontData []byte) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	font := e.loadTextFont(doc, fontData)
	if font == 0 {
		return fmt.Errorf("PDFium failed to load font for inserted text")
	}
	defer e.closeFont(font)

	size := spec.FontSize
	if size <= 0 {
		size = 12
	}
	lineMult := spec.LineHeight
	if lineMult <= 0 {
		lineMult = 1.25
	}
	tr := e.pageTransform(doc, page, pageIndex)
	lineIdx := 0
	for line := range strings.SplitSeq(spec.Text, "\n") {
		if line == "" {
			lineIdx++
			continue
		}
		obj := e.createTextObj(doc.handle, font, size)
		if obj == 0 {
			return fmt.Errorf("PDFium failed to create text object")
		}
		u16 := encodeUTF16(line)
		if e.textSetText(obj, &u16[0]) == 0 {
			e.objDestroy(obj)
			return fmt.Errorf("PDFium failed to set inserted text")
		}
		e.objSetFill(obj, uint32(spec.Color.R), uint32(spec.Color.G), uint32(spec.Color.B), uint32(spec.Color.A))
		baseline := PagePoint{
			X: spec.Position.X,
			Y: spec.Position.Y + size + float32(lineIdx)*size*lineMult,
		}
		px, py := tr.PageToPDF(baseline)
		e.transformForPageRotation(obj, tr.Rotation, float64(px), float64(py))
		e.pageInsertObj(page, obj)
		lineIdx++
	}
	if e.generateContent(page) == 0 {
		return fmt.Errorf("PDFium failed to generate page content after text insert")
	}
	return nil
}

// InsertImage embeds an RGBA image (preserving alpha transparency) into a 0-based page.
func (e *Engine) InsertImage(ctx context.Context, doc *Document, pageIndex int, spec ImageInsertSpec) error {
	if err := e.checkModify(doc); err != nil {
		return err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if spec.Image == nil || spec.Rect.W <= 0 || spec.Rect.H <= 0 {
		return fmt.Errorf("image and positive destination rectangle are required")
	}
	if e.newImageObj == nil || e.imageSetBitmap == nil || e.imageSetMatrix == nil ||
		e.pageInsertObj == nil || e.generateContent == nil || e.objDestroy == nil {
		return fmt.Errorf("%w: PDFium image insertion unavailable", ErrUnsupported)
	}
	bgra, w, h := imageToBGRA(spec.Image)
	if w <= 0 || h <= 0 {
		return fmt.Errorf("image has empty bounds")
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.insertImageLocked(doc, pageIndex, spec.Rect, bgra, w, h)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) insertImageLocked(doc *Document, pageIndex int, rect PageRect, bgra []byte, w, h int) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	var pin runtime.Pinner
	pin.Pin(&bgra[0])
	defer pin.Unpin()

	const formatBGRA = 4
	bitmap := e.createBitmap(int32(w), int32(h), formatBGRA, unsafe.Pointer(&bgra[0]), int32(w*4))
	if bitmap == 0 {
		return fmt.Errorf("PDFium failed to allocate image bitmap")
	}
	defer e.destroyBitmap(bitmap)

	imgObj := e.newImageObj(doc.handle)
	if imgObj == 0 {
		return fmt.Errorf("PDFium failed to create image object")
	}
	if e.imageSetBitmap(nil, 0, imgObj, bitmap) == 0 {
		e.objDestroy(imgObj)
		return fmt.Errorf("PDFium failed to attach bitmap to image object")
	}

	// Map unit image space [0,1]x[0,1] into PDF user space across any intrinsic page rotation.
	tr := e.pageTransform(doc, page, pageIndex)
	ox, oy := tr.PageToPDF(PagePoint{X: rect.X, Y: rect.Y + rect.H})
	brx, bry := tr.PageToPDF(PagePoint{X: rect.X + rect.W, Y: rect.Y + rect.H})
	tlx, tly := tr.PageToPDF(PagePoint{X: rect.X, Y: rect.Y})
	if e.imageSetMatrix(imgObj,
		float64(brx-ox), float64(bry-oy),
		float64(tlx-ox), float64(tly-oy),
		float64(ox), float64(oy),
	) == 0 {
		e.objDestroy(imgObj)
		return fmt.Errorf("PDFium failed to position image object")
	}
	e.pageInsertObj(page, imgObj)
	if e.generateContent(page) == 0 {
		return fmt.Errorf("PDFium failed to generate page content after image insert")
	}
	return nil
}

func imageToBGRA(src image.Image) ([]byte, int, int) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	rgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	out := make([]byte, len(rgba.Pix))
	for i := 0; i < len(rgba.Pix); i += 4 {
		out[i+0] = rgba.Pix[i+2] // B
		out[i+1] = rgba.Pix[i+1] // G
		out[i+2] = rgba.Pix[i+0] // R
		out[i+3] = rgba.Pix[i+3] // A
	}
	return out, w, h
}
