package pdfium

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// PageCropState records a page's previous crop box for lossless undo.
type PageCropState struct {
	Page    int
	HasCrop bool
	Box     [4]float32 // left, bottom, right, top in PDF user space
}

// RotatePages persistently rotates the given 0-based pages by delta clockwise
// quarter turns and returns the updated document page sizes.
func (e *Engine) RotatePages(ctx context.Context, doc *Document, pages []int, delta int) ([]render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, err
	}
	if e.setPageRotation == nil || e.pageRotation == nil {
		return nil, fmt.Errorf("%w: PDFium page rotation unavailable", ErrUnsupported)
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	var sizes []render.PageSize
	var runErr error
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && runErr == nil {
			runErr = readErr
		}
	}()
	updated := slices.Clone(doc.Pages)
	for _, p := range unique {
		page := e.loadPage(doc.handle, int32(p))
		if page == 0 {
			runErr = fmt.Errorf("cannot load page %d", p+1)
			return nil, runErr
		}
		cur := int(e.pageRotation(page))
		e.setPageRotation(page, int32((cur+delta)&3))
		e.closePage(page)
		size, err := e.readSize(doc, p)
		if err != nil {
			runErr = err
			return nil, runErr
		}
		updated[p] = size
	}
	doc.Pages = updated
	sizes = slices.Clone(doc.Pages)
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return sizes, nil
}

// CropPage sets the crop box of a 0-based page from a displayed page rectangle
// and returns the previous crop state alongside updated page sizes.
func (e *Engine) CropPage(ctx context.Context, doc *Document, pageIndex int, rect PageRect) (PageCropState, []render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return PageCropState{}, nil, err
	}
	if e.setCropBox == nil || e.getMediaBox == nil {
		return PageCropState{}, nil, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return PageCropState{}, nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if rect.W < 1 || rect.H < 1 {
		return PageCropState{}, nil, fmt.Errorf("crop rectangle must be at least 1x1 pt")
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return PageCropState{}, nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	page := e.loadPage(doc.handle, int32(pageIndex))
	if page == 0 {
		return PageCropState{}, nil, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	prev := e.readCropState(page, pageIndex)
	tr := e.pageTransform(doc, page, pageIndex)
	pdfR := tr.RectToPDF(rect)
	var ml, mb, mr, mt float32
	if e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0 {
		ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
		pdfR.left = max(ml, min(mr, pdfR.left))
		pdfR.right = max(ml, min(mr, pdfR.right))
		pdfR.bottom = max(mb, min(mt, pdfR.bottom))
		pdfR.top = max(mb, min(mt, pdfR.top))
	}
	if pdfR.right-pdfR.left < 1 || pdfR.top-pdfR.bottom < 1 {
		e.closePage(page)
		return PageCropState{}, nil, fmt.Errorf("crop rectangle outside page media box")
	}
	e.setCropBox(page, pdfR.left, pdfR.bottom, pdfR.right, pdfR.top)
	e.closePage(page)
	size, err := e.readSize(doc, pageIndex)
	if err != nil {
		return PageCropState{}, nil, err
	}
	updated := slices.Clone(doc.Pages)
	updated[pageIndex] = size
	doc.Pages = updated
	if readErr := doc.finishRead(); readErr != nil {
		return PageCropState{}, nil, readErr
	}
	return prev, slices.Clone(doc.Pages), nil
}

// ResetCrop resets the crop box of the given 0-based pages to their media boxes
// and returns the prior crop states for undo.
func (e *Engine) ResetCrop(ctx context.Context, doc *Document, pages []int) ([]PageCropState, []render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, nil, err
	}
	if e.setCropBox == nil || e.getMediaBox == nil {
		return nil, nil, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	prevs := make([]PageCropState, len(unique))
	updated := slices.Clone(doc.Pages)
	for i, p := range unique {
		page := e.loadPage(doc.handle, int32(p))
		if page == 0 {
			return nil, nil, fmt.Errorf("cannot load page %d", p+1)
		}
		prevs[i] = e.readCropState(page, p)
		var ml, mb, mr, mt float32
		if e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0 {
			ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
			e.setCropBox(page, ml, mb, mr, mt)
		}
		e.closePage(page)
		size, err := e.readSize(doc, p)
		if err != nil {
			return nil, nil, err
		}
		updated[p] = size
	}
	doc.Pages = updated
	if readErr := doc.finishRead(); readErr != nil {
		return nil, nil, readErr
	}
	return prevs, slices.Clone(doc.Pages), nil
}

// RestoreCropStates restores previously recorded crop boxes.
func (e *Engine) RestoreCropStates(ctx context.Context, doc *Document, states []PageCropState) ([]render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, err
	}
	if e.setCropBox == nil || e.getMediaBox == nil {
		return nil, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	updated := slices.Clone(doc.Pages)
	for _, st := range states {
		if st.Page < 0 || st.Page >= len(updated) {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, st.Page+1)
		}
		page := e.loadPage(doc.handle, int32(st.Page))
		if page == 0 {
			return nil, fmt.Errorf("cannot load page %d", st.Page+1)
		}
		if st.HasCrop {
			e.setCropBox(page, st.Box[0], st.Box[1], st.Box[2], st.Box[3])
		} else {
			var ml, mb, mr, mt float32
			if e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0 {
				ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
				e.setCropBox(page, ml, mb, mr, mt)
			}
		}
		e.closePage(page)
		size, err := e.readSize(doc, st.Page)
		if err != nil {
			return nil, err
		}
		updated[st.Page] = size
	}
	doc.Pages = updated
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return slices.Clone(doc.Pages), nil
}

func (e *Engine) readCropState(page uintptr, pageIndex int) PageCropState {
	st := PageCropState{Page: pageIndex}
	if e.getCropBox != nil && e.getCropBox(page, &st.Box[0], &st.Box[1], &st.Box[2], &st.Box[3]) != 0 {
		st.HasCrop = true
	}
	return st
}

// InsertBlankPage inserts an empty page of size points at 0-based insertAt.
func (e *Engine) InsertBlankPage(ctx context.Context, doc *Document, insertAt int, size render.PageSize) ([]render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, err
	}
	if e.newPage == nil {
		return nil, fmt.Errorf("%w: PDFium page creation unavailable", ErrUnsupported)
	}
	if insertAt < 0 || insertAt > len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, insertAt+1)
	}
	if len(doc.Pages)+1 > maxPages {
		return nil, ErrLimit
	}
	if !validSize(size.Width) || !validSize(size.Height) {
		size = render.PageSize{Width: 595.28, Height: 841.89}
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	page := e.newPage(doc.handle, int32(insertAt), float64(size.Width), float64(size.Height))
	if page == 0 {
		return nil, fmt.Errorf("PDFium failed to create blank page")
	}
	e.closePage(page)
	actual, err := e.readSize(doc, insertAt)
	if err != nil {
		actual = size
	}
	doc.Pages = slices.Insert(slices.Clone(doc.Pages), insertAt, actual)
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return slices.Clone(doc.Pages), nil
}

// DeletePages removes the specified 0-based pages. At least one page must remain.
func (e *Engine) DeletePages(ctx context.Context, doc *Document, pages []int) ([]render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, err
	}
	if e.deletePage == nil {
		return nil, fmt.Errorf("%w: PDFium page deletion unavailable", ErrUnsupported)
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, err
	}
	if len(unique) >= len(doc.Pages) {
		return nil, fmt.Errorf("cannot delete all pages from document")
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	updated := slices.Clone(doc.Pages)
	for i := len(unique) - 1; i >= 0; i-- {
		p := unique[i]
		e.deletePage(doc.handle, int32(p))
		updated = slices.Delete(updated, p, p+1)
	}
	doc.Pages = updated
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return slices.Clone(doc.Pages), nil
}

// MovePages moves the specified unique 0-based pages to destIndex (0-based position
// in the final page order, in [0, len(Pages)-len(pages)]). It returns the oldToNew
// page index map and updated page sizes.
func (e *Engine) MovePages(ctx context.Context, doc *Document, pages []int, destIndex int) ([]int, []render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return nil, nil, err
	}
	if e.movePages == nil {
		return nil, nil, fmt.Errorf("%w: PDFium page reordering unavailable", ErrUnsupported)
	}
	if len(pages) == 0 {
		return nil, slices.Clone(doc.Pages), nil
	}
	seen := make(map[int]struct{}, len(pages))
	indices := make([]int32, len(pages))
	for i, p := range pages {
		if p < 0 || p >= len(doc.Pages) {
			return nil, nil, fmt.Errorf("%w: %d", ErrInvalidPage, p+1)
		}
		if _, dup := seen[p]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate page %d", ErrInvalidPage, p+1)
		}
		seen[p] = struct{}{}
		indices[i] = int32(p)
	}
	maxDest := len(doc.Pages) - len(pages)
	if destIndex < 0 || destIndex > maxDest {
		return nil, nil, fmt.Errorf("%w: destination %d out of range", ErrInvalidPage, destIndex+1)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	if e.movePages(doc.handle, &indices[0], cLong(len(indices)), int32(destIndex)) == 0 {
		return nil, nil, fmt.Errorf("PDFium failed to move pages")
	}

	// Build oldToNew mapping and reorder doc.Pages to match PDFium's new order.
	n := len(doc.Pages)
	newOrder := make([]int, 0, n)
	remaining := make([]int, 0, n-len(pages))
	for i := range n {
		if _, moved := seen[i]; !moved {
			remaining = append(remaining, i)
		}
	}
	newOrder = append(newOrder, remaining[:destIndex]...)
	newOrder = append(newOrder, pages...)
	newOrder = append(newOrder, remaining[destIndex:]...)

	oldToNew := make([]int, n)
	newPages := make([]render.PageSize, n)
	for newIdx, oldIdx := range newOrder {
		oldToNew[oldIdx] = newIdx
		newPages[newIdx] = doc.Pages[oldIdx]
	}
	doc.Pages = newPages
	if readErr := doc.finishRead(); readErr != nil {
		return nil, nil, readErr
	}
	return oldToNew, slices.Clone(doc.Pages), nil
}

// ImportPages imports 0-based srcPages (or all pages when empty) from srcData
// into doc at 0-based insertAt. Returns the number of imported pages and updated sizes.
func (e *Engine) ImportPages(ctx context.Context, doc *Document, srcData []byte, srcPassword string, srcPages []int, insertAt int) (int, []render.PageSize, error) {
	if err := e.checkModify(doc); err != nil {
		return 0, nil, err
	}
	if e.importPagesByIndex == nil {
		return 0, nil, fmt.Errorf("%w: PDFium page import unavailable", ErrUnsupported)
	}
	if len(srcData) == 0 {
		return 0, nil, ErrInvalidPDF
	}
	if len(srcData) > MaxPDFBytes {
		return 0, nil, ErrLimit
	}
	if insertAt < 0 || insertAt > len(doc.Pages) {
		return 0, nil, fmt.Errorf("%w: %d", ErrInvalidPage, insertAt+1)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	srcHandle, cleanupSrc, err := e.openSourceHandle(srcData, srcPassword)
	if err != nil {
		return 0, nil, err
	}
	defer cleanupSrc()

	indices, err := e.resolveImportIndices(srcHandle, srcPages, len(doc.Pages))
	if err != nil {
		return 0, nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer doc.finishRead()
	if e.importPagesByIndex(doc.handle, srcHandle, &indices[0], cLong(len(indices)), int32(insertAt)) == 0 {
		return 0, nil, fmt.Errorf("PDFium failed to import pages")
	}
	importedSizes := make([]render.PageSize, len(indices))
	var sizeErr error
	for i := range indices {
		size, err := e.readSize(doc, insertAt+i)
		if err != nil {
			sizeErr = err
			continue
		}
		importedSizes[i] = size
	}
	// Always keep doc.Pages synchronized with PDFium's updated page count.
	doc.Pages = slices.Insert(slices.Clone(doc.Pages), insertAt, importedSizes...)
	if readErr := doc.finishRead(); readErr != nil {
		return 0, nil, readErr
	}
	if sizeErr != nil {
		return 0, nil, sizeErr
	}
	return len(indices), slices.Clone(doc.Pages), nil
}

func (e *Engine) openSourceHandle(srcData []byte, password string) (uintptr, func(), error) {
	if strings.ContainsRune(password, 0) {
		return 0, nil, fmt.Errorf("%w: password contains NUL", ErrInvalidPDF)
	}
	var pin runtime.Pinner
	pin.Pin(&srcData[0])
	var pass *byte
	if password != "" {
		buf := cString(password)
		defer clear(buf)
		pass = &buf[0]
	}
	handle, code := e.loadDocument(&srcData[0], uintptr(len(srcData)), pass)
	if handle == 0 {
		pin.Unpin()
		if code == 4 {
			return 0, nil, ErrPassword
		}
		return 0, nil, fmt.Errorf("%w (PDFium error %d)", ErrInvalidPDF, code)
	}
	return handle, func() {
		e.closeDocument(handle)
		pin.Unpin()
	}, nil
}

func (e *Engine) resolveImportIndices(srcHandle uintptr, srcPages []int, existing int) ([]int32, error) {
	srcCount := int(e.pageCount(srcHandle))
	if srcCount <= 0 {
		return nil, fmt.Errorf("%w: source has no pages", ErrInvalidPDF)
	}
	var indices []int32
	if len(srcPages) == 0 {
		indices = make([]int32, srcCount)
		for i := range srcCount {
			indices[i] = int32(i)
		}
	} else {
		indices = make([]int32, len(srcPages))
		for i, p := range srcPages {
			if p < 0 || p >= srcCount {
				return nil, fmt.Errorf("%w: source page %d", ErrInvalidPage, p+1)
			}
			indices[i] = int32(p)
		}
	}
	if existing+len(indices) > maxPages {
		return nil, ErrLimit
	}
	return indices, nil
}

// ExportPages writes a standalone PDF containing the requested 0-based pages to w.
func (e *Engine) ExportPages(ctx context.Context, doc *Document, w io.Writer, pages []int, opts SaveOptions) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if w == nil {
		return fmt.Errorf("export writer is nil")
	}
	if e.createDocument == nil || e.importPagesByIndex == nil || e.saveAsCopy == nil {
		return fmt.Errorf("%w: PDFium page export unavailable", ErrUnsupported)
	}
	if len(pages) == 0 {
		return fmt.Errorf("%w: no pages to export", ErrInvalidPage)
	}
	indices := make([]int32, len(pages))
	for i, p := range pages {
		if p < 0 || p >= len(doc.Pages) {
			return fmt.Errorf("%w: %d", ErrInvalidPage, p+1)
		}
		indices[i] = int32(p)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	e.flushCachedPage(doc)
	doc.startRead(ctx)
	dst := e.createDocument()
	if dst == 0 {
		_ = doc.finishRead()
		return fmt.Errorf("PDFium failed to create export document")
	}
	defer e.closeDocument(dst)
	if e.importPagesByIndex(dst, doc.handle, &indices[0], cLong(len(indices)), 0) == 0 {
		_ = doc.finishRead()
		return fmt.Errorf("PDFium failed to copy pages for export")
	}
	err := e.saveHandle(ctx, dst, w, opts)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

// FlattenPage bakes annotations and form fields on a 0-based page into static page content.
func (e *Engine) FlattenPage(ctx context.Context, doc *Document, pageIndex int, forPrint bool) (bool, error) {
	if err := e.checkModify(doc); err != nil {
		return false, err
	}
	if e.flattenPage == nil {
		return false, fmt.Errorf("%w: PDFium page flattening unavailable", ErrUnsupported)
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return false, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	e.flushCachedPage(doc)
	doc.startRead(ctx)
	page := e.loadPage(doc.handle, int32(pageIndex))
	if page == 0 {
		_ = doc.finishRead()
		return false, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	flag := int32(0)
	if forPrint {
		flag = 1
	}
	const (
		flattenFail        = 0
		flattenSuccess     = 1
		flattenNothingToDo = 2
	)
	res := e.flattenPage(page, flag)
	if res == flattenSuccess && e.generateContent != nil {
		e.generateContent(page)
	}
	e.closePage(page)
	if readErr := doc.finishRead(); readErr != nil {
		return false, readErr
	}
	if res == flattenFail {
		return false, fmt.Errorf("PDFium failed to flatten page %d", pageIndex+1)
	}
	return res == flattenSuccess, nil
}

func (e *Engine) checkModify(doc *Document) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanModify() {
		return ErrPermission
	}
	return nil
}

func uniqueSortedPages(pages []int, count int) ([]int, error) {
	if len(pages) == 0 {
		return nil, fmt.Errorf("%w: empty page list", ErrInvalidPage)
	}
	out := slices.Clone(pages)
	slices.Sort(out)
	out = slices.Compact(out)
	for _, p := range out {
		if p < 0 || p >= count {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, p+1)
		}
	}
	return out, nil
}
