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

// PageCropState records a page's previous crop box (and effective uncropped fallback box
// for PDFs whose /MediaBox is inherited from a parent /Pages node) for lossless undo.
type PageCropState struct {
	Page        int
	HasCrop     bool
	Box         [4]float32 // left, bottom, right, top in PDF user space
	HasFallback bool
	FallbackBox [4]float32
}

// RotatePages persistently rotates the given 0-based pages by delta clockwise
// quarter turns and returns the updated document page sizes.
func (e *Engine) RotatePages(ctx context.Context, doc *Document, pages []int, delta int) (sizes []render.PageSize, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.setPageRotation == nil || e.pageRotation == nil {
		return nil, fmt.Errorf("%w: PDFium page rotation unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAssembleLocked(doc); err != nil {
		return nil, err
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			sizes, err = nil, readErr
		}
	}()
	updated := slices.Clone(doc.Pages)
	defer func() { doc.Pages = updated }()
	for _, p := range unique {
		page := e.loadPage(doc.handle, int32(p))
		if page == 0 {
			return nil, fmt.Errorf("cannot load page %d", p+1)
		}
		cur := int(e.pageRotation(page))
		e.setPageRotation(page, int32((cur+delta)&3))
		e.closePage(page)
		size, sizeErr := e.readSize(doc, p)
		if sizeErr != nil {
			return nil, sizeErr
		}
		updated[p] = size
	}
	doc.Pages = updated
	return slices.Clone(doc.Pages), nil
}

// CropPage sets the crop box of a 0-based page from a displayed page rectangle
// and returns the previous crop state alongside updated page sizes.
func (e *Engine) CropPage(ctx context.Context, doc *Document, pageIndex int, rect PageRect) (prev PageCropState, sizes []render.PageSize, err error) {
	if doc == nil {
		return PageCropState{}, nil, ErrInvalidPDF
	}
	if e.setCropBox == nil {
		return PageCropState{}, nil, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	if rect.W < 1 || rect.H < 1 {
		return PageCropState{}, nil, fmt.Errorf("crop rectangle must be at least 1x1 pt")
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return PageCropState{}, nil, err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return PageCropState{}, nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return PageCropState{}, nil, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			prev, sizes, err = PageCropState{}, nil, readErr
		}
	}()
	page := e.loadPage(doc.handle, int32(pageIndex))
	if page == 0 {
		return PageCropState{}, nil, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	prev = e.readCropState(page, pageIndex)
	tr := e.pageTransform(doc, page, pageIndex)
	pdfR := tr.RectToPDF(rect)
	var ml, mb, mr, mt float32
	hasDirectMedia := e.getMediaBox != nil && e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0
	if hasDirectMedia {
		ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
	} else if bl, bb, br, bt, ok := e.pageMediaOrBBox(page); ok {
		ml, mb, mr, mt = bl, bb, br, bt
		// Materialize an inherited /MediaBox onto the page before setting a narrower
		// /CropBox so subsequent ResetCrop and save/reopen preserve the uncropped bounds.
		if !prev.HasCrop && e.setMediaBox != nil {
			e.setMediaBox(page, ml, mb, mr, mt)
		}
		hasDirectMedia = true
	}
	if hasDirectMedia {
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
	size, sizeErr := e.readSize(doc, pageIndex)
	if sizeErr != nil {
		return PageCropState{}, nil, sizeErr
	}
	updated := slices.Clone(doc.Pages)
	updated[pageIndex] = size
	doc.Pages = updated
	return prev, slices.Clone(doc.Pages), nil
}

// ResetCrop resets the crop box of the given 0-based pages to their media boxes
// (or effective page bounding boxes when /MediaBox is inherited) and returns
// the prior crop states alongside whether any page actually changed.
func (e *Engine) ResetCrop(ctx context.Context, doc *Document, pages []int) (prevs []PageCropState, sizes []render.PageSize, changed bool, err error) {
	if doc == nil {
		return nil, nil, false, ErrInvalidPDF
	}
	if e.setCropBox == nil {
		return nil, nil, false, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return nil, nil, false, err
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, nil, false, err
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			prevs, sizes, changed, err = nil, nil, false, readErr
		}
	}()
	prevs = make([]PageCropState, len(unique))
	updated := slices.Clone(doc.Pages)
	defer func() { doc.Pages = updated }()
	for i, p := range unique {
		page := e.loadPage(doc.handle, int32(p))
		if page == 0 {
			return nil, nil, false, fmt.Errorf("cannot load page %d", p+1)
		}
		prevs[i] = e.readCropState(page, p)
		var ml, mb, mr, mt float32
		hasMedia := e.getMediaBox != nil && e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0
		if hasMedia {
			ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
		} else if prevs[i].HasCrop {
			// When /MediaBox is inherited from a parent /Pages node, FPDFPage_GetMediaBox
			// returns false; clear the narrower direct /CropBox by resetting to pageSize/BBox
			// if available, or by setting CropBox to the full uncropped MediaBox fallback.
			if bl, bb, br, bt, ok := e.pageMediaOrBBox(page); ok {
				ml, mb, mr, mt, hasMedia = bl, bb, br, bt, true
			}
		}
		if hasMedia && (!prevs[i].HasCrop || prevs[i].Box != [4]float32{ml, mb, mr, mt}) {
			if prevs[i].HasCrop {
				e.setCropBox(page, ml, mb, mr, mt)
				changed = true
			}
		}
		e.closePage(page)
		size, sizeErr := e.readSize(doc, p)
		if sizeErr != nil {
			return nil, nil, false, sizeErr
		}
		updated[p] = size
	}
	doc.Pages = updated
	return prevs, slices.Clone(doc.Pages), changed, nil
}

// RestoreCropStates restores previously recorded crop boxes.
func (e *Engine) RestoreCropStates(ctx context.Context, doc *Document, states []PageCropState) (sizes []render.PageSize, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.setCropBox == nil {
		return nil, fmt.Errorf("%w: PDFium page cropping unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	for _, st := range states {
		if st.Page < 0 || st.Page >= len(doc.Pages) {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, st.Page+1)
		}
	}
	e.flushCachedPage(doc)
	doc.contentAreas = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			sizes, err = nil, readErr
		}
	}()
	updated := slices.Clone(doc.Pages)
	defer func() { doc.Pages = updated }()
	for _, st := range states {
		page := e.loadPage(doc.handle, int32(st.Page))
		if page == 0 {
			return nil, fmt.Errorf("cannot load page %d", st.Page+1)
		}
		if st.HasCrop {
			e.setCropBox(page, st.Box[0], st.Box[1], st.Box[2], st.Box[3])
		} else {
			var ml, mb, mr, mt float32
			if e.getMediaBox != nil && e.getMediaBox(page, &ml, &mb, &mr, &mt) != 0 {
				ml, mb, mr, mt = normalizeBox(ml, mb, mr, mt)
				e.setCropBox(page, ml, mb, mr, mt)
			} else if st.HasFallback {
				e.setCropBox(page, st.FallbackBox[0], st.FallbackBox[1], st.FallbackBox[2], st.FallbackBox[3])
			}
		}
		e.closePage(page)
		size, sizeErr := e.readSize(doc, st.Page)
		if sizeErr != nil {
			return nil, sizeErr
		}
		updated[st.Page] = size
	}
	doc.Pages = updated
	return slices.Clone(doc.Pages), nil
}

func (e *Engine) readCropState(page uintptr, pageIndex int) PageCropState {
	st := PageCropState{Page: pageIndex}
	if e.getCropBox != nil && e.getCropBox(page, &st.Box[0], &st.Box[1], &st.Box[2], &st.Box[3]) != 0 {
		st.Box[0], st.Box[1], st.Box[2], st.Box[3] = normalizeBox(st.Box[0], st.Box[1], st.Box[2], st.Box[3])
		st.HasCrop = true
	}
	if l, b, r, top, ok := e.pageMediaOrBBox(page); ok {
		st.FallbackBox = [4]float32{l, b, r, top}
		st.HasFallback = true
	}
	return st
}

// InsertBlankPage inserts an empty page of size points at 0-based insertAt.
func (e *Engine) InsertBlankPage(ctx context.Context, doc *Document, insertAt int, size render.PageSize) (sizes []render.PageSize, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.newPage == nil {
		return nil, fmt.Errorf("%w: PDFium page creation unavailable", ErrUnsupported)
	}
	if !validSize(size.Width) || !validSize(size.Height) {
		size = render.PageSize{Width: 595.28, Height: 841.89}
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAssembleLocked(doc); err != nil {
		return nil, err
	}
	if insertAt < 0 || insertAt > len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, insertAt+1)
	}
	if len(doc.Pages)+1 > maxPages {
		return nil, ErrLimit
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	doc.annotAliases = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			sizes, err = nil, readErr
		}
	}()
	page := e.newPage(doc.handle, int32(insertAt), float64(size.Width), float64(size.Height))
	if page == 0 {
		return nil, fmt.Errorf("PDFium failed to create blank page")
	}
	e.closePage(page)
	actual, sizeErr := e.readSize(doc, insertAt)
	if sizeErr != nil {
		actual = size
	}
	doc.Pages = slices.Insert(slices.Clone(doc.Pages), insertAt, actual)
	return slices.Clone(doc.Pages), nil
}

// DeletePages removes the specified 0-based pages. At least one page must remain.
func (e *Engine) DeletePages(ctx context.Context, doc *Document, pages []int) (sizes []render.PageSize, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.deletePage == nil {
		return nil, fmt.Errorf("%w: PDFium page deletion unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAssembleLocked(doc); err != nil {
		return nil, err
	}
	unique, err := uniqueSortedPages(pages, len(doc.Pages))
	if err != nil {
		return nil, err
	}
	if len(unique) >= len(doc.Pages) {
		return nil, fmt.Errorf("cannot delete all pages from document")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	doc.annotAliases = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			sizes, err = nil, readErr
		}
	}()
	updated := slices.Clone(doc.Pages)
	for i := len(unique) - 1; i >= 0; i-- {
		p := unique[i]
		e.deletePage(doc.handle, int32(p))
		updated = slices.Delete(updated, p, p+1)
	}
	doc.Pages = updated
	return slices.Clone(doc.Pages), nil
}

// MovePages moves the specified unique 0-based pages to destIndex (0-based position
// in the final page order, in [0, len(Pages)-len(pages)]). It returns the oldToNew
// page index map and updated page sizes.
func (e *Engine) MovePages(ctx context.Context, doc *Document, pages []int, destIndex int) (oldToNew []int, sizes []render.PageSize, err error) {
	if doc == nil {
		return nil, nil, ErrInvalidPDF
	}
	if e.movePages == nil {
		return nil, nil, fmt.Errorf("%w: PDFium page reordering unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAssembleLocked(doc); err != nil {
		return nil, nil, err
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
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	doc.annotAliases = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			oldToNew, sizes, err = nil, nil, readErr
		}
	}()
	if e.movePages(doc.handle, &indices[0], cLong(len(indices)), int32(destIndex)) == 0 {
		return nil, nil, fmt.Errorf("PDFium failed to move pages")
	}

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

	oldToNew = make([]int, n)
	newPages := make([]render.PageSize, n)
	for newIdx, oldIdx := range newOrder {
		oldToNew[oldIdx] = newIdx
		newPages[newIdx] = doc.Pages[oldIdx]
	}
	doc.Pages = newPages
	return oldToNew, slices.Clone(doc.Pages), nil
}

// ImportPages imports 0-based srcPages (or all pages when empty) from srcData
// into doc at 0-based insertAt. Returns the number of imported pages and updated sizes.
func (e *Engine) ImportPages(ctx context.Context, doc *Document, srcData []byte, srcPassword string, srcPages []int, insertAt int) (added int, sizes []render.PageSize, err error) {
	if len(srcData) == 0 {
		return 0, nil, ErrInvalidPDF
	}
	if len(srcData) > MaxPDFBytes {
		return 0, nil, ErrLimit
	}
	return e.importPagesFromSource(ctx, doc, srcPages, insertAt, func() (uintptr, *fileSource, func(), error) {
		handle, cleanup, err := e.openSourceHandle(srcData, srcPassword)
		return handle, nil, cleanup, err
	})
}

// ImportPagesReader imports 0-based srcPages (or all pages when empty) from a
// random-access reader without loading the full source PDF into Go memory.
func (e *Engine) ImportPagesReader(ctx context.Context, doc *Document, src io.ReaderAt, srcSize int64, srcPassword string, srcPages []int, insertAt int) (added int, sizes []render.PageSize, err error) {
	if e.loadCustom == nil {
		return 0, nil, fmt.Errorf("%w: PDFium reader loading unavailable", ErrUnsupported)
	}
	if src == nil || srcSize <= 0 {
		return 0, nil, ErrInvalidPDF
	}
	if srcSize > MaxPDFBytes {
		return 0, nil, ErrLimit
	}
	return e.importPagesFromSource(ctx, doc, srcPages, insertAt, func() (uintptr, *fileSource, func(), error) {
		return e.openSourceReaderHandle(ctx, src, srcSize, srcPassword)
	})
}

func (e *Engine) importPagesFromSource(ctx context.Context, doc *Document, srcPages []int, insertAt int, openSrc func() (uintptr, *fileSource, func(), error)) (added int, sizes []render.PageSize, err error) {
	if doc == nil {
		return 0, nil, ErrInvalidPDF
	}
	if e.importPagesByIndex == nil {
		return 0, nil, fmt.Errorf("%w: PDFium page import unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkAssembleLocked(doc); err != nil {
		return 0, nil, err
	}
	if insertAt < 0 || insertAt > len(doc.Pages) {
		return 0, nil, fmt.Errorf("%w: %d", ErrInvalidPage, insertAt+1)
	}
	if err = ctx.Err(); err != nil {
		return 0, nil, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	srcHandle, srcFile, cleanupSrc, err := openSrc()
	if err != nil {
		return 0, nil, err
	}
	defer cleanupSrc()

	// Enforce source PDF extraction permissions before importing its pages.
	srcPerms := e.userPermissions(srcHandle)
	if srcPerms&(1<<4) == 0 && srcPerms&(1<<3) == 0 {
		return 0, nil, ErrPermission
	}

	indices, err := e.resolveImportIndices(srcHandle, srcPages, len(doc.Pages))
	if err != nil {
		return 0, nil, err
	}
	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	doc.annotAliases = nil
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			added, sizes, err = 0, nil, readErr
		} else if srcFile != nil && srcFile.err != nil {
			added, sizes, err = 0, nil, srcFile.err
		}
	}()
	if e.importPagesByIndex(doc.handle, srcHandle, &indices[0], cLong(len(indices)), int32(insertAt)) == 0 {
		return 0, nil, fmt.Errorf("PDFium failed to import pages")
	}
	importedSizes := make([]render.PageSize, len(indices))
	for i := range indices {
		size, sizeErr := e.readSize(doc, insertAt+i)
		if sizeErr != nil {
			// Roll back imported pages if dimensions cannot be read so doc.Pages stays exact.
			for j := len(indices) - 1; j >= 0; j-- {
				if e.deletePage != nil {
					e.deletePage(doc.handle, int32(insertAt+j))
				}
			}
			return 0, nil, sizeErr
		}
		importedSizes[i] = size
	}
	doc.Pages = slices.Insert(slices.Clone(doc.Pages), insertAt, importedSizes...)
	return len(indices), slices.Clone(doc.Pages), nil
}

func (e *Engine) openSourceReaderHandle(ctx context.Context, reader io.ReaderAt, size int64, password string) (uintptr, *fileSource, func(), error) {
	if strings.ContainsRune(password, 0) {
		return 0, nil, nil, fmt.Errorf("%w: password contains NUL", ErrInvalidPDF)
	}
	src := &fileSource{reader: reader, size: size, ctx: ctx}
	fileToken++
	src.token = fileToken
	fileSources[src.token] = src
	access := fileAccess{length: cLong(size), read: fileReader(), token: src.token}
	var pin runtime.Pinner
	pin.Pin(&access)
	var pass *byte
	if password != "" {
		buf := cString(password)
		defer clear(buf)
		pass = &buf[0]
	}
	handle, code := e.loadCustom(&access, pass)
	pin.Unpin()
	if handle == 0 {
		readErr := src.err
		delete(fileSources, src.token)
		if readErr != nil {
			return 0, nil, nil, readErr
		}
		if code == 4 {
			return 0, nil, nil, ErrPassword
		}
		return 0, nil, nil, fmt.Errorf("%w (PDFium error %d)", ErrInvalidPDF, code)
	}
	return handle, src, func() {
		e.closeDocument(handle)
		delete(fileSources, src.token)
	}, nil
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
func (e *Engine) ExportPages(ctx context.Context, doc *Document, w io.Writer, pages []int, opts SaveOptions) (err error) {
	if doc == nil {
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
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanCopy() && !doc.CanModify() {
		return ErrPermission
	}
	indices := make([]int32, len(pages))
	for i, p := range pages {
		if p < 0 || p >= len(doc.Pages) {
			return fmt.Errorf("%w: %d", ErrInvalidPage, p+1)
		}
		indices[i] = int32(p)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	e.flushCachedPage(doc)
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	dst := e.createDocument()
	if dst == 0 {
		return fmt.Errorf("PDFium failed to create export document")
	}
	defer e.closeDocument(dst)
	if e.importPagesByIndex(dst, doc.handle, &indices[0], cLong(len(indices)), 0) == 0 {
		if doc.source != nil && doc.source.err != nil {
			return doc.source.err
		}
		return fmt.Errorf("PDFium failed to copy pages for export")
	}
	// A freshly created export document has no base stream for incremental updates.
	opts.Incremental = false
	return e.saveHandle(ctx, doc, dst, w, opts)
}

// FlattenPage bakes annotations and form fields on a 0-based page into static content.
func (e *Engine) FlattenPage(ctx context.Context, doc *Document, pageIndex int, forPrint bool) (changed bool, err error) {
	if doc == nil {
		return false, ErrInvalidPDF
	}
	if e.flattenPage == nil {
		return false, fmt.Errorf("%w: PDFium page flattening unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err = e.checkModifyLocked(doc); err != nil {
		return false, err
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return false, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	delete(doc.annotAliases, pageIndex)
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			changed, err = false, readErr
		}
	}()
	page := e.loadPage(doc.handle, int32(pageIndex))
	if page == 0 {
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
	if res == flattenFail {
		return false, fmt.Errorf("PDFium failed to flatten page %d", pageIndex+1)
	}
	return res == flattenSuccess, nil
}

func (e *Engine) checkModifyLocked(doc *Document) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanModify() {
		return ErrPermission
	}
	return nil
}

func (e *Engine) checkAssembleLocked(doc *Document) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanAssemble() {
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
