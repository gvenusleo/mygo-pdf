package pdf

import (
	"context"
	"sync"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// OutlineResult is a snapshot of one displayed document's outline.
type OutlineResult struct {
	RequestGeneration   uint64
	DisplayedGeneration uint64
	Entries             []OutlineEntry
	Truncated           bool
	Err                 error
}

// OutlineEntry is a document heading. Page is one-based, or zero if the
// entry has no supported local destination.
type OutlineEntry struct {
	Title    string
	Page     int
	Children []OutlineEntry
	owner    *Viewer
	document uint64
	target   pdfium.Destination
	page     int
}

type outlineFrame struct {
	handle uintptr
	into   *[]OutlineEntry
	depth  int
}

type outlineJob struct {
	origCtx context.Context
	ctx     context.Context
	result  OutlineResult
	finish  func(OutlineResult)
	frames  []outlineFrame
	seen    map[uintptr]struct{}
}

// ReadOutline schedules a snapshot and calls onResult on the window thread.
// Once a non-zero request ID is returned, onResult is guaranteed to be called
// (with an error if canceled, superseded by a newer request or load, cleared,
// or closed). It returns zero if the viewer is closed, loading, or without a
// document, the context is already canceled, or the callback is nil.
func (v *Viewer) ReadOutline(ctx context.Context, onResult func(OutlineResult)) uint64 {
	if ctx == nil {
		ctx = context.Background()
	}
	if v.closed || v.cancelLoad != nil || v.document == 0 || ctx.Err() != nil || onResult == nil {
		return 0
	}
	v.cancelOutlineRequest()
	origCtx := ctx
	ctx, v.cancelOutline = context.WithCancel(ctx)
	v.outlineID++
	reqID, docID := v.outlineID, v.document
	var doneOnce sync.Once
	finish := func(res OutlineResult) {
		doneOnce.Do(func() {
			v.publish(func() {
				if v.outlineID == reqID && v.activeOutline != nil && v.activeOutline.result.RequestGeneration == reqID {
					v.activeOutline = nil
					if v.cancelOutline != nil {
						v.cancelOutline()
						v.cancelOutline = nil
					}
				}
				onResult(res)
			})
		})
	}
	job := &outlineJob{
		origCtx: origCtx,
		ctx:     ctx,
		finish:  finish,
		seen:    make(map[uintptr]struct{}),
		result:  OutlineResult{RequestGeneration: reqID, DisplayedGeneration: docID},
	}
	job.frames = []outlineFrame{{into: &job.result.Entries, depth: 1}}
	v.activeOutline = job
	w := v.worker
	w.mu.Lock()
	w.outline = job
	w.mu.Unlock()
	w.signal()
	return reqID
}

func (v *Viewer) cancelOutlineRequest() {
	if v.cancelOutline != nil {
		v.cancelOutline()
		v.cancelOutline = nil
	}
	if job := v.activeOutline; job != nil {
		v.activeOutline = nil
		err := job.origCtx.Err()
		if err == nil {
			err = ErrDocumentClosed
		}
		job.finish(OutlineResult{
			RequestGeneration:   job.result.RequestGeneration,
			DisplayedGeneration: job.result.DisplayedGeneration,
			Err:                 err,
		})
	}
}

// GoToOutline navigates to a local destination from the current viewer and
// document. It returns false if the entry cannot be used. Deferred navigation
// errors appear in State.Err.
func (v *Viewer) GoToOutline(entry OutlineEntry) bool {
	if v.closed || entry.owner != v || entry.document != v.document || entry.page < 0 || entry.page >= len(v.pages) {
		return false
	}
	v.navigateToWhenSized(entry.page, func() { v.goToDestination(entry.page, entry.target) })
	return true
}

func (v *Viewer) readOutlineStep(e *engine, doc *document, job *outlineJob) {
	if job.ctx.Err() == nil && doc != nil && doc.ID == job.result.DisplayedGeneration && v.advanceOutline(e, doc, job) {
		return
	}
	w := v.worker
	w.mu.Lock()
	if w.outline == job {
		w.outline = nil
	}
	w.mu.Unlock()
	if job.ctx.Err() != nil {
		err := job.origCtx.Err()
		if err == nil {
			err = ErrDocumentClosed
		}
		job.finish(OutlineResult{
			RequestGeneration:   job.result.RequestGeneration,
			DisplayedGeneration: job.result.DisplayedGeneration,
			Err:                 err,
		})
		return
	}
	if doc == nil || doc.ID != job.result.DisplayedGeneration {
		job.result.Err = ErrDocumentClosed
	}
	job.finish(job.result)
}

func (v *Viewer) advanceOutline(e *engine, doc *document, job *outlineJob) bool {
	frame := job.frames[len(job.frames)-1]
	job.frames = job.frames[:len(job.frames)-1]
	if _, seen := job.seen[frame.handle]; seen || len(job.seen) >= 10_000 {
		job.result.Truncated = true
		return len(job.frames) > 0 && len(job.seen) < 10_000
	}
	bookmark, handle, err := e.ReadBookmark(job.ctx, doc, frame.handle)
	if err != nil || handle == 0 {
		job.result.Err = err
		return false
	}
	job.seen[handle] = struct{}{}
	job.result.Truncated = job.result.Truncated || bookmark.TitleOmitted
	*frame.into = append(*frame.into, OutlineEntry{Title: bookmark.Title, Page: bookmark.Page + 1, owner: v,
		document: doc.ID, page: bookmark.Page, target: bookmark.Target})
	if bookmark.Next != 0 {
		job.frames = append(job.frames, outlineFrame{bookmark.Next, frame.into, frame.depth})
	}
	if bookmark.Child != 0 {
		if frame.depth == 64 {
			job.result.Truncated = true
		} else {
			entry := &(*frame.into)[len(*frame.into)-1]
			// The parent's next sibling is appended after its child frame is consumed.
			job.frames = append(job.frames, outlineFrame{bookmark.Child, &entry.Children, frame.depth + 1})
		}
	}
	return len(job.frames) > 0
}
