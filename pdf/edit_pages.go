package pdf

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// FlattenTarget controls whether flattened appearances match screen display or print output.
type FlattenTarget uint8

const (
	FlattenDisplay FlattenTarget = iota
	FlattenPrint
)

// RotatePages persistently rotates the given 1-based pages by quarterTurns clockwise.
func (e *Editor) RotatePages(ctx context.Context, pages []int, quarterTurns int) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAssemble(); err != nil {
		return err
	}
	indices, err := e.toZeroBasedUnique(pages)
	if err != nil {
		return err
	}
	delta := quarterTurns & 3
	if delta == 0 {
		return nil
	}
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		sizes, err := eng.RotatePages(ctx, doc, indices, delta)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		outcome := editOutcome{dirtyPages: indices, pages: sizes}
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				s, err := eng.RotatePages(ctx, doc, indices, (4-delta)&3)
				return editOutcome{dirtyPages: indices, pages: s}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				s, err := eng.RotatePages(ctx, doc, indices, delta)
				return editOutcome{dirtyPages: indices, pages: s}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// CropPage sets the crop box of a 1-based page from a displayed page rectangle.
func (e *Editor) CropPage(ctx context.Context, page int, rect PageRect) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireModify(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if rect.W < 1 || rect.H < 1 {
		return fmt.Errorf("crop rectangle must be at least 1x1 pt")
	}
	pdfRect := toPDFiumRect(rect)
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		prev, sizes, err := eng.CropPage(ctx, doc, idx, pdfRect)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		outcome := editOutcome{dirtyPages: []int{idx}, pages: sizes}
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				s, err := eng.RestoreCropStates(ctx, doc, []pdfium.PageCropState{prev})
				return editOutcome{dirtyPages: []int{idx}, pages: s}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				_, s, err := eng.CropPage(ctx, doc, idx, pdfRect)
				return editOutcome{dirtyPages: []int{idx}, pages: s}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// ResetCrop restores the given 1-based pages' crop boxes to their media boxes.
func (e *Editor) ResetCrop(ctx context.Context, pages []int) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireModify(); err != nil {
		return err
	}
	indices, err := e.toZeroBasedUnique(pages)
	if err != nil {
		return err
	}
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		prevs, sizes, changed, err := eng.ResetCrop(ctx, doc, indices)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		if !changed {
			return editOutcome{noOp: true}, historyOp{}, nil
		}
		outcome := editOutcome{dirtyPages: indices, pages: sizes}
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				s, err := eng.RestoreCropStates(ctx, doc, prevs)
				return editOutcome{dirtyPages: indices, pages: s}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				_, s, _, err := eng.ResetCrop(ctx, doc, indices)
				return editOutcome{dirtyPages: indices, pages: s}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// InsertBlankPage inserts a blank page after the 1-based afterPage (0 inserts before page 1).
// A zero size defaults to A4 (595.28 x 841.89 pt).
func (e *Editor) InsertBlankPage(ctx context.Context, afterPage int, size PageSize) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAssemble(); err != nil {
		return err
	}
	if afterPage < 0 || afterPage > len(e.v.pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, afterPage)
	}
	insertAt := afterPage
	renderSize := toRenderPageSize(size)
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		oldCount := len(doc.Pages)
		sizes, err := eng.InsertBlankPage(ctx, doc, insertAt, renderSize)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		outcome := editOutcome{
			dirtyPages: []int{insertAt},
			pages:      sizes,
			oldToNew:   insertPageMap(oldCount, insertAt, 1),
		}
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				s, err := eng.DeletePages(ctx, doc, []int{insertAt})
				return editOutcome{pages: s, oldToNew: deletePageMap(before, []int{insertAt})}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				s, err := eng.InsertBlankPage(ctx, doc, insertAt, renderSize)
				return editOutcome{dirtyPages: []int{insertAt}, pages: s, oldToNew: insertPageMap(before, insertAt, 1)}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// DeletePages removes the specified 1-based pages with lossless stash-backed undo.
func (e *Editor) DeletePages(ctx context.Context, pages []int) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAssemble(); err != nil {
		return err
	}
	indices, err := e.toZeroBasedUnique(pages)
	if err != nil {
		return err
	}
	if len(indices) >= len(e.v.pages) {
		return fmt.Errorf("cannot delete all pages from document")
	}
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		oldCount := len(doc.Pages)
		stashIDs, err := eng.StashPages(ctx, doc, indices)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		sizes, err := eng.DeletePages(ctx, doc, indices)
		if err != nil {
			eng.DropStashedPages(doc, stashIDs)
			return editOutcome{}, historyOp{}, err
		}
		empty := AnnotationID("")
		outcome := editOutcome{
			pages:    sizes,
			oldToNew: deletePageMap(oldCount, indices),
			selected: &empty,
		}
		op := historyOp{
			stashIDs: stashIDs,
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				s, err := eng.RestoreStashedPages(ctx, doc, indices, stashIDs, false)
				return editOutcome{
					dirtyPages: indices,
					pages:      s,
					oldToNew:   restoreDeletedPageMap(before, indices),
				}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				s, err := eng.DeletePages(ctx, doc, indices)
				none := AnnotationID("")
				return editOutcome{pages: s, oldToNew: deletePageMap(before, indices), selected: &none}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// MovePages moves the given unique 1-based pages so they appear starting at 1-based
// position destPage (in [1, PageCount-len(pages)+1] of the resulting document).
func (e *Editor) MovePages(ctx context.Context, pages []int, destPage int) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAssemble(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("%w: empty page list", ErrInvalidPage)
	}
	seen := make(map[int]struct{}, len(pages))
	indices := make([]int, len(pages))
	for i, p := range pages {
		idx := p - 1
		if idx < 0 || idx >= len(e.v.pages) {
			return fmt.Errorf("%w: %d", ErrInvalidPage, p)
		}
		if _, dup := seen[idx]; dup {
			return fmt.Errorf("%w: duplicate page %d", ErrInvalidPage, p)
		}
		seen[idx] = struct{}{}
		indices[i] = idx
	}
	destIndex := destPage - 1
	if destIndex < 0 || destIndex > len(e.v.pages)-len(indices) {
		return fmt.Errorf("%w: destination %d out of range", ErrInvalidPage, destPage)
	}
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		oldToNew, sizes, err := eng.MovePages(ctx, doc, indices, destIndex)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		if isIdentityMap(oldToNew) {
			return editOutcome{noOp: true}, historyOp{}, nil
		}
		// Moving a contiguous ascending block is directly reversible in O(len(indices))
		// instead of rewriting the full document page tree via invOrder.
		var undoIndices []int
		undoDest := 0
		if contiguousAscending(indices) {
			undoIndices = make([]int, len(indices))
			for i := range undoIndices {
				undoIndices[i] = destIndex + i
			}
			undoDest = indices[0]
		} else {
			undoIndices = slices.Clone(oldToNew)
		}
		outcome := editOutcome{pages: sizes, oldToNew: oldToNew}
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				m, s, err := eng.MovePages(ctx, doc, undoIndices, undoDest)
				return editOutcome{pages: s, oldToNew: m}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				m, s, err := eng.MovePages(ctx, doc, indices, destIndex)
				return editOutcome{pages: s, oldToNew: m}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

func contiguousAscending(indices []int) bool {
	for i := 1; i < len(indices); i++ {
		if indices[i] != indices[i-1]+1 {
			return false
		}
	}
	return len(indices) > 0
}

func isIdentityMap(m []int) bool {
	for i, v := range m {
		if i != v {
			return false
		}
	}
	return true
}

// ImportPages imports 1-based srcPages (or all pages when empty) from src bytes
// after the 1-based afterPage (0 inserts before page 1).
func (e *Editor) ImportPages(ctx context.Context, src []byte, srcPassword string, srcPages []int, afterPage int) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAssemble(); err != nil {
		return err
	}
	if len(src) == 0 {
		return ErrInvalidPDF
	}
	if len(src) > MaxPDFBytes {
		return ErrLimit
	}
	zeroSrc, err := e.validateImportArgs(srcPages, afterPage)
	if err != nil {
		return err
	}
	insertAt := afterPage
	srcCopy := bytes.Clone(src)
	docID := e.v.document
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		oldCount := len(doc.Pages)
		added, sizes, err := eng.ImportPages(ctx, doc, srcCopy, srcPassword, zeroSrc, insertAt)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		addedRange := make([]int, added)
		for i := range added {
			addedRange[i] = insertAt + i
		}
		// Stash only the imported pages for Redo so srcCopy (up to 256 MiB) is released immediately.
		stashIDs, stashErr := eng.StashPages(ctx, doc, addedRange)
		var fallbackSrc []byte
		if stashErr != nil {
			fallbackSrc = srcCopy
		}
		srcCopy = nil
		outcome := editOutcome{
			dirtyPages: addedRange,
			pages:      sizes,
			oldToNew:   insertPageMap(oldCount, insertAt, added),
		}
		op := historyOp{
			stashIDs: stashIDs,
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				s, err := eng.DeletePages(ctx, doc, addedRange)
				return editOutcome{pages: s, oldToNew: deletePageMap(before, addedRange)}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				before := len(doc.Pages)
				if len(stashIDs) > 0 {
					s, err := eng.RestoreStashedPages(ctx, doc, addedRange, stashIDs, false)
					return editOutcome{dirtyPages: addedRange, pages: s, oldToNew: insertPageMap(before, insertAt, added)}, err
				}
				_, s, err := eng.ImportPages(ctx, doc, fallbackSrc, srcPassword, zeroSrc, insertAt)
				return editOutcome{dirtyPages: addedRange, pages: s, oldToNew: insertPageMap(before, insertAt, added)}, err
			},
		}
		return outcome, op, nil
	})
	return nil
}

// ImportPagesReaderAt imports 1-based srcPages (or all pages when empty) from a
// random-access source without copying the full PDF into memory. Keep src open
// and stable until the returned released channel closes. When an error is
// returned synchronously, released is already closed.
func (e *Editor) ImportPagesReaderAt(ctx context.Context, src io.ReaderAt, size int64, srcPassword string, srcPages []int, afterPage int) (released <-chan struct{}, err error) {
	done := make(chan struct{})
	release := sync.OnceFunc(func() { close(done) })
	if err := e.beginMutation(ctx); err != nil {
		release()
		return done, err
	}
	if err := e.requireAssemble(); err != nil {
		release()
		return done, err
	}
	if src == nil || size <= 0 {
		release()
		return done, ErrInvalidPDF
	}
	if size > MaxPDFBytes {
		release()
		return done, ErrLimit
	}
	zeroSrc, err := e.validateImportArgs(srcPages, afterPage)
	if err != nil {
		release()
		return done, err
	}
	insertAt := afterPage
	_, linked, cleanup := e.linkContext(ctx)
	docID, docCtx := e.v.document, e.v.docContext
	finishAll := sync.OnceFunc(func() {
		cleanup()
		release()
	})
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: finishAll,
		run: func(eng *engine, doc *document) {
			defer finishAll()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			e.flushPendingFormHistory(docCtx, eng, doc)
			oldCount := len(doc.Pages)
			added, sizes, importErr := eng.ImportPagesReader(linked, doc, src, size, srcPassword, zeroSrc, insertAt)
			// Release src as soon as PDFium finishes importing so callers waiting on
			// released before pumping UI updates cannot deadlock with publishResult.
			release()
			if importErr != nil {
				e.publishResult(docCtx, docID, editOutcome{}, e.workerHistory.snapshot(), importErr)
				return
			}
			addedRange := make([]int, added)
			for i := range added {
				addedRange[i] = insertAt + i
			}
			stashIDs, stashErr := eng.StashPages(docCtx, doc, addedRange)
			if stashErr != nil {
				// Without a stash snapshot we cannot redo after releasing src; roll back cleanly.
				_, _ = eng.DeletePages(docCtx, doc, addedRange)
				e.publishResult(docCtx, docID, editOutcome{}, e.workerHistory.snapshot(), stashErr)
				return
			}
			outcome := editOutcome{
				dirtyPages: addedRange,
				pages:      sizes,
				oldToNew:   insertPageMap(oldCount, insertAt, added),
			}
			op := historyOp{
				stashIDs: stashIDs,
				undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
					before := len(doc.Pages)
					s, err := eng.DeletePages(ctx, doc, addedRange)
					return editOutcome{pages: s, oldToNew: deletePageMap(before, addedRange)}, err
				},
				redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
					before := len(doc.Pages)
					s, err := eng.RestoreStashedPages(ctx, doc, addedRange, stashIDs, false)
					return editOutcome{dirtyPages: addedRange, pages: s, oldToNew: insertPageMap(before, insertAt, added)}, err
				},
			}
			dropped := e.workerHistory.push(op)
			eng.DropStashedPages(doc, dropped)
			e.publishResult(docCtx, docID, outcome, e.workerHistory.snapshot(), nil)
		},
	})
	return done, nil
}

func (e *Editor) validateImportArgs(srcPages []int, afterPage int) ([]int, error) {
	if afterPage < 0 || afterPage > len(e.v.pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, afterPage)
	}
	zeroSrc := make([]int, len(srcPages))
	for i, p := range srcPages {
		if p < 1 {
			return nil, fmt.Errorf("%w: source page %d", ErrInvalidPage, p)
		}
		zeroSrc[i] = p - 1
	}
	return zeroSrc, nil
}

// FlattenPage bakes annotations and form fields on a 1-based page into static content.
func (e *Editor) FlattenPage(ctx context.Context, page int, target FlattenTarget) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireModify(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	forPrint := target == FlattenPrint
	e.submitMutation(ctx, e.v.document, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runFlattenPage(ctx, eng, doc, idx, forPrint)
	})
	return nil
}

func runFlattenPage(ctx context.Context, eng *engine, doc *document, idx int, forPrint bool) (editOutcome, historyOp, error) {
	stashIDs, err := eng.StashPages(ctx, doc, []int{idx})
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash := false
	defer func() {
		if !keepStash {
			eng.DropStashedPages(doc, stashIDs)
		}
	}()
	changed, err := eng.FlattenPage(ctx, doc, idx, forPrint)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	if !changed {
		return editOutcome{noOp: true}, historyOp{}, nil
	}
	buildOutcome := func(callCtx context.Context, sel *AnnotationID) (editOutcome, error) {
		annots, err := eng.ListAnnotations(callCtx, doc, idx)
		if err != nil {
			return editOutcome{}, err
		}
		forms, _ := eng.ListFormFields(callCtx, doc, idx)
		out := annotOutcome(idx, annots, sel)
		out.formFields = map[int][]FormField{idx: convertFormFields(forms)}
		out.invalidateText = true
		return out, nil
	}
	empty := AnnotationID("")
	outcome, err := buildOutcome(ctx, &empty)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash = true
	op := historyOp{
		stashIDs: stashIDs,
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if len(stashIDs) > 0 {
				if _, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, stashIDs, true); err != nil {
					return editOutcome{}, err
				}
			}
			return buildOutcome(ctx, nil)
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if _, err := eng.FlattenPage(ctx, doc, idx, forPrint); err != nil {
				return editOutcome{}, err
			}
			return buildOutcome(ctx, &empty)
		},
	}
	return outcome, op, nil
}

// ExportPages writes a new standalone PDF containing the given 1-based pages
// (in the order specified) to w without modifying the displayed document.
// Once a non-zero request ID is returned, onDone is guaranteed to be called on
// the UI thread (including with an error on cancellation, document switch, or close).
func (e *Editor) ExportPages(ctx context.Context, w io.Writer, pages []int, opts SaveOptions, onDone func(error)) uint64 {
	if err := e.beginMutation(ctx); err != nil || w == nil || len(pages) == 0 {
		return 0
	}
	indices := make([]int, len(pages))
	for i, p := range pages {
		idx := p - 1
		if idx < 0 || idx >= len(e.v.pages) {
			return 0
		}
		indices[i] = idx
	}
	return e.submitSaveOp(ctx, func(callCtx context.Context, eng *engine, doc *document, _ uint64) error {
		return eng.ExportPages(callCtx, doc, w, indices, pdfium.SaveOptions{
			Version: opts.Version,
		})
	}, onDone)
}

func (e *Editor) toZeroBasedUnique(pages []int) ([]int, error) {
	if err := e.checkReady(); err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("%w: empty page list", ErrInvalidPage)
	}
	out := make([]int, len(pages))
	for i, p := range pages {
		idx := p - 1
		if idx < 0 || idx >= len(e.v.pages) {
			return nil, fmt.Errorf("%w: %d", ErrInvalidPage, p)
		}
		out[i] = idx
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func insertPageMap(oldCount, insertAt, added int) []int {
	m := make([]int, oldCount)
	for i := range oldCount {
		if i < insertAt {
			m[i] = i
		} else {
			m[i] = i + added
		}
	}
	return m
}

func deletePageMap(oldCount int, deletedSorted []int) []int {
	m := make([]int, oldCount)
	removed := 0
	for i := range oldCount {
		if removed < len(deletedSorted) && deletedSorted[removed] == i {
			m[i] = -1
			removed++
		} else {
			m[i] = i - removed
		}
	}
	return m
}

func restoreDeletedPageMap(beforeCount int, insertedSorted []int) []int {
	newCount := beforeCount + len(insertedSorted)
	m := make([]int, beforeCount)
	oldIdx := 0
	insIdx := 0
	for newIdx := range newCount {
		if insIdx < len(insertedSorted) && insertedSorted[insIdx] == newIdx {
			insIdx++
			continue
		}
		m[oldIdx] = newIdx
		oldIdx++
	}
	return m
}
