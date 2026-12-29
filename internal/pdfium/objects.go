package pdfium

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"runtime"
	"strings"
	"unsafe"
)

const (
	maxImageDim    = 16384
	maxImagePixels = 64_000_000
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
// to embed into a page's content stream. When Data contains raw JPEG bytes and
// PDFium supports inline JPEG loading, Data is embedded directly without re-encoding.
type ImageInsertSpec struct {
	Rect  PageRect
	Image image.Image
	Data  []byte
}

// InsertText inserts one or more lines of text into a 0-based page's content stream.
func (e *Engine) InsertText(ctx context.Context, doc *Document, pageIndex int, spec TextInsertSpec, resolver FontResolver) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	if spec.Text == "" {
		return nil
	}
	if e.createTextObj == nil || e.textSetText == nil || e.pageInsertObj == nil ||
		e.generateContent == nil || e.objDestroy == nil ||
		e.objSetFill == nil || e.objTransform == nil {
		return fmt.Errorf("%w: PDFium text object insertion unavailable", ErrUnsupported)
	}
	fontData, err := resolveFontBytes(spec.FontFamily, spec.Text, resolver)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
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
	return e.insertTextLocked(doc, pageIndex, spec, fontData)
}

func (e *Engine) insertTextLocked(doc *Document, pageIndex int, spec TextInsertSpec, fontData []byte) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	keepPage := false
	defer func() { release(keepPage) }()

	font, err := e.loadCachedTextFont(doc, fontData)
	if err != nil {
		return err
	}

	size := spec.FontSize
	if size <= 0 {
		size = 12
	}
	lineMult := spec.LineHeight
	if lineMult <= 0 {
		lineMult = 1.25
	}
	tr := e.pageTransform(doc, page, pageIndex)
	normalized := normalizeNewlines(spec.Text)
	var inserted []uintptr
	rollback := func() {
		if e.pageRemoveObj != nil {
			for i := len(inserted) - 1; i >= 0; i-- {
				if e.pageRemoveObj(page, inserted[i]) != 0 {
					e.objDestroy(inserted[i])
				}
			}
		}
	}

	lineIdx := 0
	for line := range strings.SplitSeq(normalized, "\n") {
		if line == "" {
			lineIdx++
			continue
		}
		obj := e.createTextObj(doc.handle, font, size)
		if obj == 0 {
			rollback()
			return fmt.Errorf("PDFium failed to create text object")
		}
		u16 := encodeUTF16(line)
		if e.textSetText(obj, &u16[0]) == 0 {
			e.objDestroy(obj)
			rollback()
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
		inserted = append(inserted, obj)
		lineIdx++
	}
	if e.generateContent(page) == 0 {
		rollback()
		return fmt.Errorf("PDFium failed to generate page content after text insert")
	}
	doc.contentAreas = nil
	keepPage = true
	return nil
}

// InsertImage embeds an RGBA image or raw JPEG bytes into a 0-based page's content stream.
func (e *Engine) InsertImage(ctx context.Context, doc *Document, pageIndex int, spec ImageInsertSpec) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	if spec.Rect.W <= 0 || spec.Rect.H <= 0 {
		return fmt.Errorf("image and positive destination rectangle are required")
	}
	if spec.Image == nil && len(spec.Data) == 0 {
		return fmt.Errorf("image and positive destination rectangle are required")
	}
	if e.newImageObj == nil || e.imageSetMatrix == nil ||
		e.pageInsertObj == nil || e.generateContent == nil || e.objDestroy == nil {
		return fmt.Errorf("%w: PDFium image insertion unavailable", ErrUnsupported)
	}

	var prep preparedImage
	if isJPEGBytes(spec.Data) && e.imageLoadJpegInline != nil {
		prep = preparedImage{jpeg: spec.Data}
	} else {
		if spec.Image == nil {
			return fmt.Errorf("decoded image is required")
		}
		if e.imageSetBitmap == nil {
			return fmt.Errorf("%w: PDFium image bitmap unavailable", ErrUnsupported)
		}
		prep, err = prepareImagePixels(spec.Image)
		if err != nil {
			return err
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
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
	return e.insertImageLocked(doc, pageIndex, spec.Rect, prep)
}

type preparedImage struct {
	jpeg   []byte
	bgra   []byte
	width  int
	height int
	opaque bool
}

func isJPEGBytes(data []byte) bool {
	return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
}

func prepareImagePixels(src image.Image) (preparedImage, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return preparedImage{}, fmt.Errorf("image has empty bounds")
	}
	if w > maxImageDim || h > maxImageDim || int64(w)*int64(h) > maxImagePixels {
		return preparedImage{}, fmt.Errorf("%w: image dimensions %dx%d exceed limit", ErrLimit, w, h)
	}
	rgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	// Swap R and B in place to avoid allocating a second full pixel buffer.
	pix := rgba.Pix
	opaque := true
	for i := 0; i < len(pix); i += 4 {
		pix[i+0], pix[i+2] = pix[i+2], pix[i+0]
		if pix[i+3] != 0xff {
			opaque = false
		}
	}
	return preparedImage{bgra: pix, width: w, height: h, opaque: opaque}, nil
}

func (e *Engine) insertImageLocked(doc *Document, pageIndex int, rect PageRect, prep preparedImage) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	keepPage := false
	defer func() { release(keepPage) }()

	tr := e.pageTransform(doc, page, pageIndex)
	imgObj, err := e.createImageObjectLocked(doc, tr, rect, prep)
	if err != nil {
		return err
	}
	e.pageInsertObj(page, imgObj)
	if e.generateContent(page) == 0 {
		if e.pageRemoveObj != nil && e.pageRemoveObj(page, imgObj) != 0 {
			e.objDestroy(imgObj)
		}
		return fmt.Errorf("PDFium failed to generate page content after image insert")
	}
	doc.contentAreas = nil
	keepPage = true
	return nil
}

// createImageObjectLocked allocates and positions an FPDF_PAGEOBJECT image under mu.
func (e *Engine) createImageObjectLocked(doc *Document, tr PageTransform, rect PageRect, prep preparedImage) (uintptr, error) {
	imgObj := e.newImageObj(doc.handle)
	if imgObj == 0 {
		return 0, fmt.Errorf("PDFium failed to create image object")
	}
	if len(prep.jpeg) > 0 && e.imageLoadJpegInline != nil {
		if !e.loadJpegIntoObjLocked(imgObj, prep.jpeg) {
			e.objDestroy(imgObj)
			return 0, fmt.Errorf("PDFium failed to load JPEG image object")
		}
	} else {
		var pin runtime.Pinner
		pin.Pin(&prep.bgra[0])
		defer pin.Unpin()
		// Use BGRx for opaque images so PDFium skips creating an unnecessary 8-bit /SMask.
		const (
			formatBGRx = 3
			formatBGRA = 4
		)
		format := int32(formatBGRA)
		if prep.opaque {
			format = formatBGRx
		}
		bitmap := e.createBitmap(int32(prep.width), int32(prep.height), format, unsafe.Pointer(&prep.bgra[0]), int32(prep.width*4))
		if bitmap == 0 {
			e.objDestroy(imgObj)
			return 0, fmt.Errorf("PDFium failed to allocate image bitmap")
		}
		defer e.destroyBitmap(bitmap)
		if e.imageSetBitmap(nil, 0, imgObj, bitmap) == 0 {
			e.objDestroy(imgObj)
			return 0, fmt.Errorf("PDFium failed to attach bitmap to image object")
		}
	}

	// Map unit image space [0,1]x[0,1] into PDF user space across any intrinsic page rotation.
	ox, oy := tr.PageToPDF(PagePoint{X: rect.X, Y: rect.Y + rect.H})
	brx, bry := tr.PageToPDF(PagePoint{X: rect.X + rect.W, Y: rect.Y + rect.H})
	tlx, tly := tr.PageToPDF(PagePoint{X: rect.X, Y: rect.Y})
	if e.imageSetMatrix(imgObj,
		float64(brx-ox), float64(bry-oy),
		float64(tlx-ox), float64(tly-oy),
		float64(ox), float64(oy),
	) == 0 {
		e.objDestroy(imgObj)
		return 0, fmt.Errorf("PDFium failed to position image object")
	}
	return imgObj, nil
}

func (e *Engine) loadJpegIntoObjLocked(imgObj uintptr, data []byte) bool {
	src := &fileSource{reader: bytes.NewReader(data), size: int64(len(data))}
	fileToken++
	src.token = fileToken
	fileSources[src.token] = src
	defer delete(fileSources, src.token)
	access := fileAccess{length: cLong(len(data)), read: fileReader(), token: src.token}
	var pin runtime.Pinner
	pin.Pin(&access)
	defer pin.Unpin()
	return e.imageLoadJpegInline(nil, 0, imgObj, &access) != 0 && src.err == nil
}

func normalizeNewlines(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}
