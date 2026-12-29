package pdfium

import (
	"context"
	"fmt"
	"slices"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// StashPages copies the given 0-based page indices into the document's private
// in-memory undo stash and returns stable stash IDs in the same order.
func (e *Engine) StashPages(ctx context.Context, doc *Document, pages []int) (ids []uint64, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.createDocument == nil || e.importPagesByIndex == nil || e.deletePage == nil {
		return nil, fmt.Errorf("%w: PDFium stash operations unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			ids, err = nil, readErr
		}
	}()
	return e.stashPagesLocked(doc, pages)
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
// indices (which must be strictly ascending).
func (e *Engine) RestoreStashedPages(ctx context.Context, doc *Document, targets []int, stashIDs []uint64, replace bool) (sizes []render.PageSize, err error) {
	if doc == nil {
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
	if doc.handle == 0 || doc.stashDoc == 0 {
		return nil, ErrInvalidPDF
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	// Validate all stash IDs, target bounds, ordering, and page limits before mutating doc.
	srcIndices := make([]int32, len(stashIDs))
	finalCount := len(doc.Pages)
	if !replace {
		finalCount += len(targets)
		if finalCount > maxPages {
			return nil, ErrLimit
		}
	}
	for i, target := range targets {
		srcIdx := slices.Index(doc.stashIDs, stashIDs[i])
		if srcIdx < 0 {
			return nil, fmt.Errorf("%w: stash page %d", ErrNotFound, stashIDs[i])
		}
		srcIndices[i] = int32(srcIdx)
		if replace {
			if target < 0 || target >= len(doc.Pages) {
				return nil, fmt.Errorf("%w: %d", ErrInvalidPage, target+1)
			}
		} else {
			if i > 0 && target <= targets[i-1] {
				return nil, fmt.Errorf("%w: restore targets must be strictly ascending", ErrInvalidPage)
			}
			if target < 0 || target > len(doc.Pages)+i {
				return nil, fmt.Errorf("%w: %d", ErrInvalidPage, target+1)
			}
		}
	}

	e.resetFormEnvLocked(doc)
	doc.contentAreas = nil
	if replace {
		for _, target := range targets {
			delete(doc.annotAliases, target)
		}
	} else {
		doc.annotAliases = nil
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			sizes, err = nil, readErr
		}
	}()

	updated := slices.Clone(doc.Pages)
	defer func() { doc.Pages = updated }()
	for i, target := range targets {
		idx := srcIndices[i]
		if e.importPagesByIndex(doc.handle, doc.stashDoc, &idx, 1, int32(target)) == 0 {
			return nil, fmt.Errorf("cannot restore page %d from undo stash", target+1)
		}
		if replace {
			e.deletePage(doc.handle, int32(target+1))
		}
		size, sizeErr := e.readSize(doc, target)
		if replace {
			if sizeErr == nil {
				updated[target] = size
			}
		} else {
			updated = slices.Insert(updated, target, size)
		}
		if sizeErr != nil {
			return nil, sizeErr
		}
	}
	doc.Pages = updated
	return slices.Clone(doc.Pages), nil
}

// DropStashedPages releases pages from the undo stash once evicted from history.
func (e *Engine) DropStashedPages(doc *Document, stashIDs []uint64) {
	if doc == nil || len(stashIDs) == 0 || e.deletePage == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.stashDoc == 0 {
		return
	}
	for _, id := range stashIDs {
		idx := slices.Index(doc.stashIDs, id)
		if idx < 0 {
			continue
		}
		e.deletePage(doc.stashDoc, int32(idx))
		doc.stashIDs = slices.Delete(doc.stashIDs, idx, idx+1)
	}
	// Close the empty stash document so PDFium reclaims indirect object streams.
	if len(doc.stashIDs) == 0 {
		e.closeDocument(doc.stashDoc)
		doc.stashDoc = 0
	}
}
