package pdfium

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"runtime"
	"strings"
	"unsafe"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// MaxPDFBytes is the maximum input size for a single PDF.
const MaxPDFBytes = 256 << 20

const maxPages = 100_000

var (
	ErrInvalidPDF  = errors.New("invalid PDF")
	ErrPassword    = errors.New("PDF requires a password")
	ErrLimit       = errors.New("PDF exceeds resource limits")
	ErrPermission  = errors.New("PDF permissions disallow this operation")
	ErrInvalidPage = errors.New("invalid PDF page index")
	ErrNotFound    = errors.New("PDF object not found")
)

type Document struct {
	ID              uint64
	handle          uintptr
	pin             runtime.Pinner
	Pages           []render.PageSize
	copy            bool
	accessible      bool
	modify          bool
	annotate        bool
	fillForms       bool
	assemble        bool
	source          *fileSource
	contentAreas    map[int]Rect
	cachedPage      uintptr
	cachedPageIndex int
	cachedPageInUse bool
	formPage        uintptr
	formPageIndex   int
	formPageInUse   bool
	annotAliases    map[int]map[string]int
	nextAnnotAlias  uint64
	stashDoc        uintptr
	stashIDs        []uint64
	nextStash       uint64
	fonts           map[[32]byte]uintptr
	widgetPages     map[int]bool
	formHandle      uintptr
	formInfo        *formFillInfo
	formPin         runtime.Pinner
	formTextFocused bool
	formCursor      int32
}

func (doc *Document) CanCopy() bool      { return doc != nil && doc.copy }
func (doc *Document) CanModify() bool    { return doc != nil && doc.modify }
func (doc *Document) CanAssemble() bool  { return doc != nil && (doc.modify || doc.assemble) }
func (doc *Document) CanAnnotate() bool  { return doc != nil && doc.annotate }
func (doc *Document) CanFillForms() bool { return doc != nil && (doc.fillForms || doc.annotate) }

func (e *Engine) Open(ctx context.Context, id uint64, data []byte) (*Document, error) {
	return e.OpenBytes(ctx, id, data, "")
}

func (e *Engine) OpenBytes(ctx context.Context, id uint64, data []byte, password string) (*Document, error) {
	if len(data) == 0 {
		return nil, ErrInvalidPDF
	}
	if len(data) > MaxPDFBytes {
		return nil, ErrLimit
	}
	return e.open(ctx, &Document{ID: id}, password, func(doc *Document, pass *byte) (uintptr, cLong) {
		// PDFium may read this Go memory until the document closes.
		doc.pin.Pin(&data[0])
		return e.loadDocument(&data[0], uintptr(len(data)), pass)
	})
}

func (e *Engine) OpenReader(ctx context.Context, id uint64, reader io.ReaderAt, size int64, password string, release func()) (*Document, error) {
	if e.loadCustom == nil {
		return nil, fmt.Errorf("%w: PDFium reader loading unavailable", ErrUnsupported)
	}
	if reader == nil || size <= 0 {
		return nil, ErrInvalidPDF
	}
	if size > MaxPDFBytes {
		return nil, ErrLimit
	}
	source := &fileSource{reader: reader, size: size, release: release}
	return e.open(ctx, &Document{ID: id, source: source}, password, func(_ *Document, pass *byte) (uintptr, cLong) {
		fileToken++
		source.token = fileToken
		fileSources[fileToken] = source
		access := fileAccess{length: cLong(size), read: fileReader(), token: fileToken}
		var pin runtime.Pinner
		pin.Pin(&access)
		defer pin.Unpin()
		return e.loadCustom(&access, pass)
	})
}

func (e *Engine) open(ctx context.Context, doc *Document, password string, load func(*Document, *byte) (uintptr, cLong)) (*Document, error) {
	mu.Lock()
	defer mu.Unlock()
	if strings.ContainsRune(password, 0) {
		e.releaseSource(doc)
		return nil, fmt.Errorf("%w: password contains NUL", ErrInvalidPDF)
	}
	if err := ctx.Err(); err != nil {
		e.releaseSource(doc)
		return nil, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	doc.startRead(ctx)
	var pass *byte
	if password != "" {
		buf := cString(password)
		defer clear(buf)
		pass = &buf[0]
	}
	handle, code := load(doc, pass)
	doc.handle = handle
	var err error
	if doc.handle == 0 {
		err = fmt.Errorf("%w (PDFium error %d)", ErrInvalidPDF, code)
		if code == 4 {
			err = ErrPassword
		}
	} else {
		err = e.readPages(ctx, doc)
		permissions := e.userPermissions(doc.handle)
		// ISO 32000-1 Table 22 user access permission flags (0-based bit offsets).
		doc.modify = permissions&(1<<3) != 0
		doc.copy = permissions&(1<<4) != 0
		doc.annotate = permissions&(1<<5) != 0
		doc.fillForms = permissions&(1<<8) != 0
		doc.accessible = permissions&(1<<9) != 0
		doc.assemble = permissions&(1<<10) != 0
	}
	if readErr := doc.finishRead(); readErr != nil {
		err = readErr
	}
	if err != nil {
		e.close(doc)
		return nil, err
	}
	return doc, nil
}

func (e *Engine) readPages(ctx context.Context, doc *Document) error {
	count := e.pageCount(doc.handle)
	if count <= 0 {
		return fmt.Errorf("%w: no pages", ErrInvalidPDF)
	}
	if count > maxPages {
		return fmt.Errorf("%w: %d pages", ErrLimit, count)
	}
	doc.Pages = make([]render.PageSize, count)
	if doc.source != nil {
		return nil
	}
	for i := range doc.Pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := e.readSize(doc, i)
		if err != nil {
			return err
		}
		doc.Pages[i] = size
	}
	return nil
}

func (e *Engine) readSize(doc *Document, index int) (size render.PageSize, err error) {
	if e.pageSize(doc.handle, int32(index), &size) == 0 || !validSize(size.Width) || !validSize(size.Height) {
		return render.PageSize{}, fmt.Errorf("%w: cannot read dimensions of page %d", ErrInvalidPDF, index+1)
	}
	return size, nil
}

func (e *Engine) ReadPageSize(ctx context.Context, doc *Document, index int, background bool) (size render.PageSize, err error) {
	mu.lock(ctx, background)
	defer mu.Unlock()
	if err = ctx.Err(); err != nil {
		return size, err
	}
	doc.startRead(ctx)
	size, err = e.readSize(doc, index)
	if readErr := doc.finishRead(); readErr != nil {
		return render.PageSize{}, readErr
	}
	return size, err
}

func validSize(size float32) bool {
	return size >= 0.01 && size <= 1_000_000
}

func (e *Engine) releaseSource(doc *Document) {
	if doc != nil && doc.source != nil {
		delete(fileSources, doc.source.token)
		if doc.source.release != nil {
			doc.source.release()
		}
		doc.source = nil
	}
}

func (e *Engine) close(doc *Document) {
	if doc != nil {
		// Release form focus, page handles, cached fonts, and form environment
		// strictly before closing the document.
		e.flushCachedPage(doc)
		e.closeFormEnvLocked(doc)
		for _, font := range doc.fonts {
			if font != 0 && e.closeFont != nil {
				e.closeFont(font)
			}
		}
		doc.fonts = nil
		doc.widgetPages = nil
		if doc.handle != 0 {
			e.closeDocument(doc.handle)
			doc.handle = 0
		}
		if doc.stashDoc != 0 {
			e.closeDocument(doc.stashDoc)
			doc.stashDoc = 0
			doc.stashIDs = nil
		}
		doc.pin.Unpin()
		e.releaseSource(doc)
	}
}

func (e *Engine) closeFormEnvLocked(doc *Document) {
	if doc == nil {
		return
	}
	if doc.formHandle != 0 && e.exitFormFill != nil {
		e.exitFormFill(doc.formHandle)
		doc.formHandle = 0
		doc.formInfo = nil
		doc.formPin.Unpin()
	}
	doc.formTextFocused = false
	doc.formCursor = 0
}

// resetFormEnvLocked tears down the form-fill environment after structural page
// edits or flattening so PDFium's internal interactive form cache never holds
// stale page or widget pointers.
func (e *Engine) resetFormEnvLocked(doc *Document) {
	if doc == nil {
		return
	}
	e.flushCachedPage(doc)
	e.closeFormEnvLocked(doc)
	doc.widgetPages = nil
}

func (e *Engine) flushCachedPage(doc *Document) {
	if doc == nil {
		return
	}
	// Blur any focused form field before closing or mutating pages to avoid dangling form state.
	if doc.formHandle != 0 && e.formKillFocus != nil {
		page, pageIdx := doc.cachedPage, doc.cachedPageIndex
		if doc.formPage != 0 {
			page, pageIdx = doc.formPage, doc.formPageIndex
		}
		if activeFormDoc == nil {
			e.beginFormCall(doc, page, pageIdx)
			e.formKillFocus(doc.formHandle)
			e.endFormCall()
		} else {
			e.formKillFocus(doc.formHandle)
		}
	}
	doc.formTextFocused = false
	doc.formCursor = 0
	if doc.formPage != 0 && !doc.formPageInUse {
		e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
		doc.formPage = 0
	}
	if doc.cachedPage != 0 && !doc.cachedPageInUse {
		e.closeFormPage(doc, doc.cachedPage, doc.cachedPageIndex)
		doc.cachedPage = 0
	}
}

func (e *Engine) closeFormPage(doc *Document, page uintptr, pageIdx int) {
	if doc != nil && doc.formHandle != 0 && e.formBeforeClosePage != nil {
		if activeFormDoc == nil {
			e.beginFormCall(doc, page, pageIdx)
			e.formBeforeClosePage(page, doc.formHandle)
			e.endFormCall()
		} else {
			e.formBeforeClosePage(page, doc.formHandle)
		}
	}
	e.closePage(page)
}

func (e *Engine) afterLoadFormPage(doc *Document, page uintptr, index int) {
	if doc != nil && doc.formHandle != 0 && e.formAfterLoadPage != nil {
		if activeFormDoc == nil {
			e.beginFormCall(doc, page, index)
			e.formAfterLoadPage(page, doc.formHandle)
			e.endFormCall()
		} else {
			e.formAfterLoadPage(page, doc.formHandle)
		}
	}
}

// acquireFormPage returns a dedicated pinned page handle for interactive AcroForm
// events so rendering or indexing other pages never evicts or blurs the active form.
// Caller must hold mu and invoke release under mu.
func (e *Engine) acquireFormPage(doc *Document, index int) (uintptr, func(keep bool)) {
	if doc.formPage != 0 && doc.formPageIndex == index {
		if !doc.formPageInUse {
			doc.formPageInUse = true
			return doc.formPage, func(keep bool) {
				doc.formPageInUse = false
				if !keep && doc.formPage != 0 {
					e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
					doc.formPage = 0
				}
			}
		}
	}
	if doc.formPage != 0 && !doc.formPageInUse {
		if doc.formHandle != 0 && e.formKillFocus != nil {
			e.beginFormCall(doc, doc.formPage, doc.formPageIndex)
			e.formKillFocus(doc.formHandle)
			e.endFormCall()
		}
		doc.formTextFocused = false
		doc.formCursor = 0
		e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
		doc.formPage = 0
	}
	// Adopt the idle cached page if it already matches index so we skip FPDF_LoadPage.
	if !doc.cachedPageInUse && doc.cachedPage != 0 && doc.cachedPageIndex == index {
		page := doc.cachedPage
		doc.cachedPage = 0
		doc.formPage = page
		doc.formPageIndex = index
		doc.formPageInUse = true
		return page, func(keep bool) {
			doc.formPageInUse = false
			if !keep && doc.formPage == page {
				e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
				doc.formPage = 0
			}
		}
	}
	page := e.loadPage(doc.handle, int32(index))
	if page == 0 {
		return 0, nil
	}
	e.afterLoadFormPage(doc, page, index)
	if !doc.formPageInUse {
		doc.formPage = page
		doc.formPageIndex = index
		doc.formPageInUse = true
		return page, func(keep bool) {
			doc.formPageInUse = false
			if !keep && doc.formPage == page {
				e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
				doc.formPage = 0
			}
		}
	}
	return page, func(bool) { e.closeFormPage(doc, page, index) }
}

// acquirePage returns a PDFium page handle, reusing either the pinned form page
// (when matching index) or the document's single-page cache when idle so
// consecutive tiles and geometry reads skip repeated FPDF_LoadPage parsing
// without disturbing an active AcroForm session on another page.
// Caller must hold mu and invoke release under mu.
func (e *Engine) acquirePage(doc *Document, index int) (uintptr, func(keep bool)) {
	if !doc.formPageInUse && doc.formPage != 0 && doc.formPageIndex == index {
		doc.formPageInUse = true
		return doc.formPage, func(bool) {
			doc.formPageInUse = false
		}
	}
	if !doc.cachedPageInUse && doc.cachedPage != 0 && doc.cachedPageIndex == index {
		doc.cachedPageInUse = true
		return doc.cachedPage, func(keep bool) {
			doc.cachedPageInUse = false
			if !keep && doc.cachedPage != 0 {
				e.closeFormPage(doc, doc.cachedPage, doc.cachedPageIndex)
				doc.cachedPage = 0
			}
		}
	}
	if !doc.cachedPageInUse && doc.cachedPage != 0 {
		e.closeFormPage(doc, doc.cachedPage, doc.cachedPageIndex)
		doc.cachedPage = 0
	}
	page := e.loadPage(doc.handle, int32(index))
	if page == 0 {
		return 0, nil
	}
	e.afterLoadFormPage(doc, page, index)
	if !doc.cachedPageInUse {
		doc.cachedPage = page
		doc.cachedPageIndex = index
		doc.cachedPageInUse = true
		return page, func(keep bool) {
			doc.cachedPageInUse = false
			if !keep && doc.cachedPage == page {
				e.closeFormPage(doc, doc.cachedPage, doc.cachedPageIndex)
				doc.cachedPage = 0
			}
		}
	}
	return page, func(bool) { e.closeFormPage(doc, page, index) }
}

func (e *Engine) Close(doc *Document) {
	if doc != nil {
		mu.Lock()
		defer mu.Unlock()
		e.close(doc)
	}
}

func (e *Engine) drawPage(ctx context.Context, doc *Document, page uintptr, key render.Key, background, progressive bool) (*image.RGBA, error) {
	region := key.Region()
	img := image.NewRGBA(image.Rectangle{Max: region.Size()})
	width, height := int32(region.Dx()), int32(region.Dy())
	const bgra = 4
	var pixels runtime.Pinner
	pixels.Pin(&img.Pix[0])
	defer pixels.Unpin()
	bitmap := e.createBitmap(width, height, bgra, unsafe.Pointer(&img.Pix[0]), int32(img.Stride))
	if bitmap == 0 {
		return nil, fmt.Errorf("cannot allocate a PDF bitmap")
	}
	defer e.destroyBitmap(bitmap)
	if e.fillBitmap(bitmap, 0, 0, width, height, 0xffffffff) == 0 {
		return nil, fmt.Errorf("cannot fill a PDF bitmap")
	}
	const annotations = 1
	const reverseByteOrder = 0x10
	x, y := -int32(region.Min.X), -int32(region.Min.Y)
	fullWidth, fullHeight := int32(key.Size.X), int32(key.Size.Y)
	if progressive && e.HasProgressiveRendering() {
		if err := e.drawProgressive(ctx, bitmap, page, x, y, fullWidth, fullHeight, int32(key.Rotation), annotations|reverseByteOrder, background); err != nil {
			return nil, err
		}
	} else {
		e.renderBitmap(bitmap, page, x, y, fullWidth, fullHeight, int32(key.Rotation), annotations|reverseByteOrder)
	}
	if doc != nil && doc.formHandle != 0 && e.fflDraw != nil && e.pageHasWidgetsCached(doc, page, key.Page) {
		if activeFormDoc == nil {
			e.beginFormCall(doc, page, key.Page)
			e.fflDraw(doc.formHandle, bitmap, page, x, y, fullWidth, fullHeight, int32(key.Rotation), annotations|reverseByteOrder)
			e.endFormCall()
		} else {
			e.fflDraw(doc.formHandle, bitmap, page, x, y, fullWidth, fullHeight, int32(key.Rotation), annotations|reverseByteOrder)
		}
	}
	return img, nil
}

// renderTransparentPage renders key.Region() of page onto a transparent bitmap
// (alpha 0 where nothing is painted). PDFium's BGRA output with reverseByteOrder
// stores straight RGBA channels, so pixels are returned as *image.NRGBA.
func (e *Engine) renderTransparentPage(page uintptr, key render.Key) (*image.NRGBA, error) {
	region := key.Region()
	if region.Empty() {
		return nil, nil
	}
	img := image.NewNRGBA(image.Rectangle{Max: region.Size()})
	width, height := int32(region.Dx()), int32(region.Dy())
	const bgra = 4
	var pixels runtime.Pinner
	pixels.Pin(&img.Pix[0])
	defer pixels.Unpin()
	bitmap := e.createBitmap(width, height, bgra, unsafe.Pointer(&img.Pix[0]), int32(img.Stride))
	if bitmap == 0 {
		return nil, fmt.Errorf("cannot allocate a PDF sprite bitmap")
	}
	defer e.destroyBitmap(bitmap)
	if e.fillBitmap(bitmap, 0, 0, width, height, 0x00000000) == 0 {
		return nil, fmt.Errorf("cannot clear a PDF sprite bitmap")
	}
	const annotations = 1
	const reverseByteOrder = 0x10
	x, y := -int32(region.Min.X), -int32(region.Min.Y)
	fullWidth, fullHeight := int32(key.Size.X), int32(key.Size.Y)
	e.renderBitmap(bitmap, page, x, y, fullWidth, fullHeight, int32(key.Rotation), annotations|reverseByteOrder)
	return img, nil
}

func (e *Engine) Render(ctx context.Context, doc *Document, key render.Key, background bool) (pixels *image.RGBA, err error) {
	if !acquireRenderSlot(ctx, background) {
		return nil, ctx.Err()
	}
	defer releaseRenderSlot(background)
	mu.lock(ctx, background)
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
	img, err := e.drawPage(ctx, doc, page, key, background, true)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return img, nil
}

func trimCString(data []byte) string {
	text, _, _ := bytes.Cut(data, []byte{0})
	return string(text)
}
