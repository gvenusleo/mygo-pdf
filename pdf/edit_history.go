package pdf

import (
	"context"
	"time"
)

const (
	maxUndoHistory   = 100
	coalesceInterval = 400 * time.Millisecond
)

// historyOp represents one reversible document edit executed on the worker thread.
type historyOp struct {
	seq         uint64
	coalesceKey string
	undo        func(ctx context.Context, e *engine, doc *document) (editOutcome, error)
	redo        func(ctx context.Context, e *engine, doc *document) (editOutcome, error)
	stashIDs    []uint64 // stashed pages owned by this step, dropped on eviction
}

// historySnapshot is a UI-thread-safe summary of the worker-owned undo/redo stack.
type historySnapshot struct {
	dirty   bool
	canUndo bool
	canRedo bool
}

// editOutcome describes what changed after an edit, undo, or redo executed on the worker.
type editOutcome struct {
	dirtyPages     []int
	annots         map[int][]Annotation
	formFields     map[int][]FormField
	pages          []pageSize // non-nil when page count or dimensions changed
	oldToNew       []int      // non-nil when pages were inserted, deleted, or reordered
	selected       *AnnotationID
	clearOverlay   bool
	invalidateText bool
	noOp           bool
	noOpPage       int
	noOpAnnot      AnnotationID
}

// editHistory maintains a bounded undo/redo stack and clean/dirty tracking.
// In live viewers it is owned exclusively by the worker goroutine so mutations,
// undo, redo, and save marks execute in strict FIFO order without stack desync.
type editHistory struct {
	limit          int
	undoStack      []historyOp
	redoStack      []historyOp
	nextSeq        uint64
	baseSeq        uint64
	currentSeq     uint64
	savedSeq       uint64
	savedValid     bool
	saveSeqs       map[uint64]uint64
	lastCoalesceAt time.Time
}

func newEditHistory(limit int) editHistory {
	if limit <= 0 {
		limit = maxUndoHistory
	}
	return editHistory{limit: limit, savedValid: true}
}

func (h *editHistory) reset() []uint64 {
	var dropped []uint64
	for _, op := range h.undoStack {
		dropped = append(dropped, op.stashIDs...)
	}
	for _, op := range h.redoStack {
		dropped = append(dropped, op.stashIDs...)
	}
	h.undoStack = nil
	h.redoStack = nil
	h.nextSeq = 0
	h.baseSeq = 0
	h.currentSeq = 0
	h.savedSeq = 0
	h.savedValid = true
	h.lastCoalesceAt = time.Time{}
	clear(h.saveSeqs)
	return dropped
}

func (h *editHistory) push(op historyOp) (droppedStash []uint64) {
	return h.pushAt(op, time.Now())
}

func (h *editHistory) pushAt(op historyOp, now time.Time) (droppedStash []uint64) {
	// Discard redo branch; if the saved point was on the redo branch it is no longer reachable.
	for _, r := range h.redoStack {
		if h.savedValid && r.seq == h.savedSeq {
			h.savedValid = false
		}
		droppedStash = append(droppedStash, r.stashIDs...)
	}
	h.redoStack = nil

	// Coalesce consecutive operations sharing a non-empty key within the short
	// window unless the previous step is a saved or in-flight save checkpoint.
	if op.coalesceKey != "" && len(h.undoStack) > 0 && !h.lastCoalesceAt.IsZero() {
		last := &h.undoStack[len(h.undoStack)-1]
		d := now.Sub(h.lastCoalesceAt)
		if last.coalesceKey == op.coalesceKey &&
			d >= 0 && d <= coalesceInterval &&
			!(h.savedValid && h.savedSeq == last.seq) &&
			!h.hasPendingSaveSeq(last.seq) {
			last.redo = op.redo
			h.lastCoalesceAt = now
			return append(droppedStash, op.stashIDs...)
		}
	}

	h.nextSeq++
	op.seq = h.nextSeq
	h.undoStack = append(h.undoStack, op)
	h.currentSeq = op.seq
	if op.coalesceKey != "" {
		h.lastCoalesceAt = now
	} else {
		h.lastCoalesceAt = time.Time{}
	}

	if len(h.undoStack) > h.limit {
		evicted := h.undoStack[0]
		h.undoStack = h.undoStack[1:]
		// Evicting the oldest step advances baseSeq to evicted.seq. States strictly
		// prior to evicted.seq (such as the previous baseSeq) are no longer reachable
		// via undo, whereas evicted.seq itself remains reachable by undoing all steps.
		if h.savedValid && h.savedSeq < evicted.seq {
			h.savedValid = false
		}
		h.baseSeq = evicted.seq
		droppedStash = append(droppedStash, evicted.stashIDs...)
	}
	return droppedStash
}

func (h *editHistory) peekUndo() (historyOp, bool) {
	if len(h.undoStack) == 0 {
		return historyOp{}, false
	}
	return h.undoStack[len(h.undoStack)-1], true
}

func (h *editHistory) commitUndo() {
	if len(h.undoStack) == 0 {
		return
	}
	op := h.undoStack[len(h.undoStack)-1]
	h.undoStack = h.undoStack[:len(h.undoStack)-1]
	h.redoStack = append(h.redoStack, op)
	h.lastCoalesceAt = time.Time{}
	if len(h.undoStack) == 0 {
		h.currentSeq = h.baseSeq
	} else {
		h.currentSeq = h.undoStack[len(h.undoStack)-1].seq
	}
}

func (h *editHistory) peekRedo() (historyOp, bool) {
	if len(h.redoStack) == 0 {
		return historyOp{}, false
	}
	return h.redoStack[len(h.redoStack)-1], true
}

func (h *editHistory) commitRedo() {
	if len(h.redoStack) == 0 {
		return
	}
	op := h.redoStack[len(h.redoStack)-1]
	h.redoStack = h.redoStack[:len(h.redoStack)-1]
	h.undoStack = append(h.undoStack, op)
	h.currentSeq = op.seq
	h.lastCoalesceAt = time.Time{}
}

// recordSave snapshots currentSeq for saveID when Save finishes serializing so
// MarkSaved(saveID) marks that exact revision rather than newer concurrent edits.
func (h *editHistory) recordSave(saveID uint64) {
	if saveID == 0 {
		return
	}
	h.lastCoalesceAt = time.Time{}
	if h.saveSeqs == nil {
		h.saveSeqs = make(map[uint64]uint64)
	}
	// Keep the token map bounded to recent saves by evicting the oldest save ID.
	if len(h.saveSeqs) >= 64 {
		var oldest uint64
		for id := range h.saveSeqs {
			if oldest == 0 || id < oldest {
				oldest = id
			}
		}
		delete(h.saveSeqs, oldest)
	}
	h.saveSeqs[saveID] = h.currentSeq
}

func (h *editHistory) hasPendingSaveSeq(seq uint64) bool {
	for _, s := range h.saveSeqs {
		if s == seq {
			return true
		}
	}
	return false
}

func (h *editHistory) markSaved(saveID uint64) {
	h.lastCoalesceAt = time.Time{}
	if saveID == 0 {
		h.savedSeq = h.currentSeq
		h.savedValid = true
		return
	}
	seq, ok := h.saveSeqs[saveID]
	delete(h.saveSeqs, saveID)
	if !ok {
		return
	}
	h.savedSeq = seq
	// The saved sequence is reachable if it is >= baseSeq and still on the active branch.
	h.savedValid = h.seqReachable(seq)
}

func (h *editHistory) seqReachable(seq uint64) bool {
	if seq == h.currentSeq || seq == h.baseSeq {
		return true
	}
	if seq < h.baseSeq {
		return false
	}
	for _, op := range h.undoStack {
		if op.seq == seq {
			return true
		}
	}
	for _, op := range h.redoStack {
		if op.seq == seq {
			return true
		}
	}
	return false
}

func (h *editHistory) dirty() bool {
	return !h.savedValid || h.currentSeq != h.savedSeq
}

func (h *editHistory) canUndo() bool { return len(h.undoStack) > 0 }
func (h *editHistory) canRedo() bool { return len(h.redoStack) > 0 }

func (h *editHistory) snapshot() historySnapshot {
	return historySnapshot{
		dirty:   h.dirty(),
		canUndo: h.canUndo(),
		canRedo: h.canRedo(),
	}
}
