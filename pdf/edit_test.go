package pdf

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/layout"
)

func newEditableTestViewer(t *testing.T, pages int) (*Viewer, *Editor, *ui.Tester, chan func()) {
	t.Helper()
	loader := testEngine(t)
	updates := make(chan func(), 16)
	v := newViewer(func(fn func()) { updates <- fn }, loader)
	v.options.Editable = true
	v.editor = newEditor(v)
	t.Cleanup(func() {
		v.Close()
		select {
		case <-v.Done():
		case <-time.After(5 * time.Second):
			t.Error("background work remained after closing editable viewer")
		}
	})
	view := ui.NewTester(func() { v.View() }, 420, 360)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.Frame()
	v.LoadBytes(t.Context(), samplePDF(pages), OpenDocument)
	await(t, updates, view, func() bool { return v.document != 0 && v.cache[0].frame != nil })
	return v, v.Editor(), view, updates
}

func TestEditHistoryInvariants(t *testing.T) {
	h := newEditHistory(3)
	if h.dirty() || h.canUndo() || h.canRedo() {
		t.Fatal("fresh history should be clean with empty stacks")
	}
	h.push(historyOp{stashIDs: []uint64{1}})
	h.push(historyOp{stashIDs: []uint64{2}})
	if !h.dirty() || !h.canUndo() || h.canRedo() {
		t.Fatal("history after 2 pushes should be dirty and undoable")
	}
	h.markSaved(0)
	if h.dirty() {
		t.Fatal("history should be clean immediately after markSaved")
	}
	// Push 3rd step, then undo back to saved baseline -> clean again.
	h.push(historyOp{stashIDs: []uint64{3}})
	if !h.dirty() {
		t.Fatal("history should be dirty after push beyond saved point")
	}
	if _, ok := h.peekUndo(); !ok {
		t.Fatal("peekUndo failed")
	}
	h.commitUndo()
	if h.dirty() || !h.canRedo() {
		t.Fatal("undoing back to savedSeq should restore clean state")
	}
	// Pushing a new branch drops the redo branch's stash IDs.
	dropped := h.push(historyOp{stashIDs: []uint64{4}})
	if len(dropped) != 1 || dropped[0] != 3 {
		t.Fatalf("branch truncation dropped = %v, want [3]", dropped)
	}
	// Pushing past capacity (3) evicts oldest step (1).
	dropped = h.push(historyOp{stashIDs: []uint64{5}})
	if len(dropped) != 1 || dropped[0] != 1 {
		t.Fatalf("capacity eviction dropped = %v, want [1]", dropped)
	}
	// Undoing past saved point (2) and pushing invalidates saved baseline.
	h.commitUndo()
	h.commitUndo()
	h.commitUndo()
	if !h.dirty() {
		t.Fatal("undoing past saved point should be dirty")
	}
	h.push(historyOp{})
	if !h.dirty() {
		t.Fatal("branching before saved point must remain dirty")
	}
}

func TestEditGeometryAndThinning(t *testing.T) {
	pts := []PagePoint{{X: 0, Y: 0}, {X: 5, Y: 0.1}, {X: 10, Y: 0}, {X: 15, Y: 0.05}, {X: 20, Y: 0}}
	thinned := thinInkStroke(pts, 0.5)
	if len(thinned) != 2 {
		t.Fatalf("collinear stroke thinned to %d points, want 2", len(thinned))
	}

	orig := PageRect{X: 100, Y: 100, W: 80, H: 40}
	if h := hitResizeHandle(orig, PagePoint{X: 180, Y: 140}, 4); h != handleSE {
		t.Fatalf("hitResizeHandle SE = %d, want %d", h, handleSE)
	}
	resized := applyResizeHandle(orig, handleSE, PagePoint{X: 220, Y: 190})
	if resized != (PageRect{X: 100, Y: 100, W: 120, H: 90}) {
		t.Fatalf("resized = %+v, want {100 100 120 90}", resized)
	}

	v := &Viewer{
		pages: []pageSize{{Width: 400, Height: 600}},
		width: 400,
		zoom:  1,
	}
	g := layout.NewGeometry(v.pages)
	for rot := range 4 {
		v.rotation = rot
		v.layout = fitLayout(g, v.viewport())
		b := v.layout.page(0)
		in := PagePoint{X: 120, Y: 240}
		vx, vy := v.pageToViewPoint(0, in, ui.Rect{W: b.W, H: b.H})
		out := v.viewToPagePoint(0, vx, vy, b)
		if math.Abs(float64(out.X-in.X)) > 1e-2 || math.Abs(float64(out.Y-in.Y)) > 1e-2 {
			t.Fatalf("rot=%d round-trip %+v -> (%f,%f) -> %+v", rot, in, vx, vy, out)
		}
	}
}

func TestEditReadOnlyModeHasNoEditor(t *testing.T) {
	v := newViewer(func(func()) {}, testEngine(t))
	t.Cleanup(func() {
		v.Close()
		<-v.Done()
	})
	if v.Editor() != nil {
		t.Fatal("read-only viewer must not expose an Editor")
	}
	if v.State().Edit.Enabled {
		t.Fatal("read-only viewer must report Edit.Enabled=false")
	}
}

func TestEditAnnotationsUndoRedoSaveAndPartialInvalidation(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 3)

	// Ensure page 0 and page 1 are cached so we can verify page 1 keeps its bitmap.
	v.setScroll(0, v.layout.page(1).Y-200)
	v.redraw()
	view.Frame()
	await(t, updates, view, func() bool { return v.cache[0].frame != nil && v.cache[1].frame != nil })
	page1Bitmap := v.cache[1].frame.bitmap
	page1RevBefore := v.pageRevision(1)

	// Add an annotation to page 1 (1-based) = index 0.
	id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:        AnnotationRect,
		Rect:        PageRect{X: 40, Y: 40, W: 120, H: 60},
		Color:       RGBA{R: 220, G: 30, B: 30, A: 255},
		HasFill:     true,
		FillColor:   RGBA{R: 255, G: 200, B: 200, A: 120},
		StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if !v.State().Edit.Dirty || !v.State().Edit.CanUndo || v.State().Edit.Selected != "" {
		t.Fatalf("unexpected edit state after add: %+v", v.State().Edit)
	}
	if v.pageRevision(0) == 0 {
		t.Fatal("edited page 0 did not advance pageRevision")
	}
	if v.pageRevision(1) != page1RevBefore || v.cache[1].frame == nil || v.cache[1].frame.bitmap != page1Bitmap {
		t.Fatal("editing page 0 unexpectedly invalidated untouched page 1 cache")
	}

	// Update annotation rect & color.
	moved := PageRect{X: 90, Y: 80, W: 150, H: 70}
	if err := ed.UpdateAnnotation(t.Context(), 1, id, AnnotationPatch{Rect: &moved}); err != nil {
		t.Fatalf("UpdateAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })

	// Undo move, then redo move.
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if !v.State().Edit.CanRedo {
		t.Fatal("expected CanRedo=true after Undo")
	}
	if err := ed.Redo(t.Context()); err != nil {
		t.Fatalf("Redo: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })

	// Save FIFO after edits and reopen in a fresh viewer to verify persistence.
	var saved bytes.Buffer
	saveDone := false
	var saveErr error
	saveReq := ed.Save(t.Context(), &saved, SaveOptions{}, func(err error) {
		saveErr = err
		saveDone = true
	})
	if saveReq == 0 {
		t.Fatal("Save returned request ID 0")
	}
	await(t, updates, view, func() bool { return saveDone })
	if saveErr != nil || saved.Len() == 0 {
		t.Fatalf("Save failed: err=%v len=%d", saveErr, saved.Len())
	}
	ed.MarkSaved(saveReq)
	await(t, updates, view, func() bool { return !v.State().Edit.Dirty })

	// Reopen saved PDF and verify annotation persisted with updated rect.
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
	var got []Annotation
	var listErr error
	listDone := false
	ed.ReadAnnotations(t.Context(), 1, func(annots []Annotation, err error) {
		got, listErr, listDone = annots, err, true
	})
	await(t, updates, view, func() bool { return listDone })
	if listErr != nil || len(got) != 1 || got[0].ID != id {
		t.Fatalf("reopened annotations = %+v err=%v, want ID %q", got, listErr, id)
	}
	if math.Abs(float64(got[0].Rect.X-moved.X)) > 1 || math.Abs(float64(got[0].Rect.W-moved.W)) > 1 {
		t.Fatalf("reopened rect = %+v, want ~%+v", got[0].Rect, moved)
	}

	// Delete annotation, then Undo -> restores it losslessly.
	if err := ed.DeleteAnnotation(t.Context(), 1, id); err != nil {
		t.Fatalf("DeleteAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo delete: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 6 })
	listDone = false
	ed.ReadAnnotations(t.Context(), 1, func(annots []Annotation, err error) {
		got, listErr, listDone = annots, err, true
	})
	await(t, updates, view, func() bool { return listDone })
	if listErr != nil || len(got) != 1 || got[0].ID != id {
		t.Fatalf("after undo delete annotations = %+v err=%v", got, listErr)
	}
}

func TestEditUIInteractiveGestures(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}

	// 1. Draw an ink stroke via pointer drag.
	ed.SetTool(ToolInk)
	ed.SetToolStyle(ToolStyle{Color: RGBA{R: 20, G: 120, B: 220, A: 255}, StrokeWidth: 3})
	view.Drag(
		ui.Point{X: pageRect.X + 40, Y: pageRect.Y + 40},
		ui.Point{X: pageRect.X + 160, Y: pageRect.Y + 120},
	)
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if len(ed.annots[0]) != 1 || ed.annots[0][0].Kind != AnnotationInk {
		t.Fatalf("expected 1 ink annotation after drag, got %+v", ed.annots[0])
	}

	// 2. Place a sticky note via click (creates and selects the note, then notifies OnEditAnnotation).
	var noteReq EditRequest
	noteNotified := false
	v.options.OnEditAnnotation = func(req EditRequest) {
		noteNotified = true
		noteReq = req
	}
	ed.SetTool(ToolNote)
	view.ClickAt(ui.Point{X: pageRect.X + 200, Y: pageRect.Y + 80})
	view.Frame()
	if !noteNotified || noteReq.Kind != AnnotationNote || noteReq.Annotation == nil || noteReq.Page != 1 {
		t.Fatalf("ToolNote click did not notify OnEditAnnotation cleanly: notified=%v req=%+v", noteNotified, noteReq)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if sel, ok := ed.SelectedAnnotation(); !ok || sel.Kind != AnnotationNote {
		t.Fatalf("ToolNote click did not create and select a note: ok=%v sel=%+v", ok, sel)
	}
	if v.State().Edit.Tool != ToolSelect {
		t.Fatalf("ToolNote click should return to ToolSelect, got %v", v.State().Edit.Tool)
	}

	// 3. Draw a rectangle, switch to Select, click & delete via Backspace, then undo via Cmd+Z.
	ed.SetTool(ToolRect)
	view.Drag(
		ui.Point{X: pageRect.X + 60, Y: pageRect.Y + 150},
		ui.Point{X: pageRect.X + 180, Y: pageRect.Y + 230},
	)
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if v.State().Edit.Selected != "" {
		t.Fatalf("newly created rectangle should not be auto-selected, got %q", v.State().Edit.Selected)
	}
	ed.SetTool(ToolSelect)
	view.ClickAt(ui.Point{X: pageRect.X + 120, Y: pageRect.Y + 190})
	if v.State().Edit.Selected == "" {
		t.Fatal("clicking rectangle in ToolSelect did not select it")
	}
	view.Key(0, ui.KeyDelete)
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if len(ed.annots[0]) != 2 {
		t.Fatalf("expected 2 annotations after delete, got %d", len(ed.annots[0]))
	}
	view.Key(ui.Cmd, ui.KeyZ)
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	if len(ed.annots[0]) != 3 {
		t.Fatalf("expected 3 annotations after Cmd+Z undo, got %d", len(ed.annots[0]))
	}
}

func TestEditOnChangeReentrancyDoesNotDeadlock(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	undone := false
	v.OnChange(func(st State) {
		if st.Edit.Revision == 1 && !undone {
			undone = true
			_ = ed.Undo(t.Context())
		}
	})
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 30, Y: 30, W: 24, H: 24},
		Color: RGBA{R: 255, G: 200, B: 0, A: 255}, Contents: "reentrant",
	}); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if v.State().Edit.Dirty {
		t.Fatal("expected clean state after reentrant undo back to initial revision")
	}
}
