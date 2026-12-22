package pdfium

import (
	"context"
	"fmt"
	"slices"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// StashPages copies the given 0-based page indices into the document's private
// in-memory undo stash and returns stable stash IDs in the same order.
func (e *Engine) StashPages(ctx context.Context, doc *Document, pages []int) ([]uint64, error) {
	if doc == nil || doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if e.createDocument == nil || e.importPagesByIndex == nil || e.deletePage == nil {
		return nil, fmt.Errorf("%w: PDFium stash operations unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	ids, err := e.stashPagesLocked(doc, pages)
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return ids, err
}

func (e *Engine) stashPagesLocked(doc *Document, pages []int) ([]uint64, error) {
	if len(pages) == 0 {
		return nil, nil
	}
	for _, p := range pages {
		if p < 0 || p >= len(doc.Pages) {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, p+1)
		}
	}
	if doc.stashDoc == 0 {
		doc.stashDoc = e.createDocument()
		if doc.stashDoc == 0 {
			return nil, fmt.Errorf("cannot create PDFium undo stash document")
		}
	}
	e.flushCachedPage(doc)
	indices := make([]int32, len(pages))
	for i, p := range pages {
		indices[i] = int32(p)
	}
	insertAt := int32(len(doc.stashIDs))
	if e.importPagesByIndex(doc.stashDoc, doc.handle, &indices[0], cLong(len(indices)), insertAt) == 0 {
		return nil, fmt.Errorf("cannot copy pages into undo stash")
	}
	ids := make([]uint64, len(pages))
	for i := range pages {
		doc.nextStash++
		ids[i] = doc.nextStash
		doc.stashIDs = append(doc.stashIDs, ids[i])
	}
	return ids, nil
}

// RestoreStashedPages restores stashed pages into doc. When replace is true,
// each target page is replaced in place; otherwise pages are inserted at target
// indices (expected in ascending order).
func (e *Engine) RestoreStashedPages(ctx context.Context, doc *Document, targets []int, stashIDs []uint64, replace bool) ([]render.PageSize, error) {
	if doc == nil || doc.handle == 0 || doc.stashDoc == 0 {
		return nil, ErrInvalidPDF
	}
	if e.importPagesByIndex == nil || e.deletePage == nil {
		return nil, fmt.Errorf("%w: PDFium stash operations unavailable", ErrUnsupported)
	}
	if len(targets) != len(stashIDs) {
		return nil, fmt.Errorf("%w: mismatched stash targets", ErrInvalidPage)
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
	defer func() { doc.Pages = updated }()
	for i, target := range targets {
		srcIdx := slices.Index(doc.stashIDs, stashIDs[i])
		if srcIdx < 0 {
			return nil, fmt.Errorf("%w: stash page %d", ErrNotFound, stashIDs[i])
		}
		if replace {
			if target < 0 || target >= len(updated) {
				return nil, fmt.Errorf("%w: %d", ErrInvalidPage, target+1)
			}
		} else if target < 0 || target > len(updated) {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, target+1)
		}
		idx := int32(srcIdx)
		if e.importPagesByIndex(doc.handle, doc.stashDoc, &idx, 1, int32(target)) == 0 {
			return nil, fmt.Errorf("cannot restore page %d from undo stash", target+1)
		}
		if replace {
			e.deletePage(doc.handle, int32(target+1))
		}
		size, err := e.readSize(doc, target)
		if replace {
			updated[target] = size
		} else {
			updated = slices.Insert(updated, target, size)
		}
		if err != nil {
			return nil, err
		}
	}
	doc.Pages = updated
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return slices.Clone(doc.Pages), nil
}

// DropStashedPages releases pages from the undo stash once evicted from history.
func (e *Engine) DropStashedPages(doc *Document, stashIDs []uint64) {
	if doc == nil || doc.stashDoc == 0 || len(stashIDs) == 0 || e.deletePage == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range stashIDs {
		idx := slices.Index(doc.stashIDs, id)
		if idx < 0 {
			continue
		}
		e.deletePage(doc.stashDoc, int32(idx))
		doc.stashIDs = slices.Delete(doc.stashIDs, idx, idx+1)
	}
}
