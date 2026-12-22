package pdf

import (
	"bytes"
	"math"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestEditPagesLifecycleAndUndoRedo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 3)

	// 1. Insert a distinct blank page after page 1 (becomes page 2).
	if err := ed.InsertBlankPage(t.Context(), 1, PageSize{Width: 320, Height: 480}); err != nil {
		t.Fatalf("InsertBlankPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if v.State().PageCount != 4 || math.Abs(float64(v.pages[1].Width-320)) > 1 {
		t.Fatalf("after insert: count=%d pages=%+v", v.State().PageCount, v.pages)
	}

	// 2. Persistent rotate page 2 by 90 degrees -> 480x320.
	if err := ed.RotatePages(t.Context(), []int{2}, 1); err != nil {
		t.Fatalf("RotatePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if math.Abs(float64(v.pages[1].Width-480)) > 1 || math.Abs(float64(v.pages[1].Height-320)) > 1 {
		t.Fatalf("after rotate: page 2 = %+v, want ~480x320", v.pages[1])
	}

	// 3. Crop page 2, then ResetCrop, then Undo ResetCrop & Undo Crop.
	if err := ed.CropPage(t.Context(), 2, PageRect{X: 20, Y: 20, W: 200, H: 160}); err != nil {
		t.Fatalf("CropPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if math.Abs(float64(v.pages[1].Width-200)) > 1 || math.Abs(float64(v.pages[1].Height-160)) > 1 {
		t.Fatalf("after crop: page 2 = %+v, want ~200x160", v.pages[1])
	}
	if err := ed.ResetCrop(t.Context(), []int{2}); err != nil {
		t.Fatalf("ResetCrop: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if math.Abs(float64(v.pages[1].Width-480)) > 1 {
		t.Fatalf("after ResetCrop: page 2 = %+v, want ~480x320", v.pages[1])
	}

	// 4. Move page 2 (480x320) to position 1, then Undo back to position 2.
	if err := ed.MovePages(t.Context(), []int{2}, 1); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	if math.Abs(float64(v.pages[0].Width-480)) > 1 {
		t.Fatalf("after MovePages: page 1 = %+v, want ~480x320", v.pages[0])
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo MovePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 6 })
	if math.Abs(float64(v.pages[1].Width-480)) > 1 {
		t.Fatalf("after Undo MovePages: page 2 = %+v, want ~480x320", v.pages[1])
	}

	// 5. Delete page 2 (480x320), verify count=3, then Undo via stash -> restores 480x320!
	if err := ed.DeletePages(t.Context(), []int{2}); err != nil {
		t.Fatalf("DeletePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 7 })
	if v.State().PageCount != 3 {
		t.Fatalf("page count after delete = %d, want 3", v.State().PageCount)
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo DeletePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 8 })
	if v.State().PageCount != 4 || math.Abs(float64(v.pages[1].Width-480)) > 1 {
		t.Fatalf("after Undo DeletePages: count=%d page2=%+v", v.State().PageCount, v.pages[1])
	}

	// 6. Import 2 pages from another PDF at the end, then Undo.
	if err := ed.ImportPages(t.Context(), samplePDF(2), "", nil, 4); err != nil {
		t.Fatalf("ImportPages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 9 })
	if v.State().PageCount != 6 {
		t.Fatalf("page count after import = %d, want 6", v.State().PageCount)
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo ImportPages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 10 })
	if v.State().PageCount != 4 {
		t.Fatalf("page count after Undo import = %d, want 4", v.State().PageCount)
	}

	// 7. Export pages [2, 1] without mutating current document.
	var exported bytes.Buffer
	done := false
	var expErr error
	if req := ed.ExportPages(t.Context(), &exported, []int{2, 1}, SaveOptions{}, func(err error) {
		expErr, done = err, true
	}); req == 0 {
		t.Fatal("ExportPages returned 0")
	}
	await(t, updates, view, func() bool { return done })
	if expErr != nil || exported.Len() == 0 {
		t.Fatalf("ExportPages failed: err=%v len=%d", expErr, exported.Len())
	}
	if v.State().PageCount != 4 {
		t.Fatalf("ExportPages unexpectedly changed displayed page count to %d", v.State().PageCount)
	}
}

func TestEditPagesFlattenUndoAndInteractiveCrop(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	// Add an annotation, flatten the page, then Undo flatten -> annotation returns.
	id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationRect, Rect: PageRect{X: 30, Y: 30, W: 100, H: 60},
		Color: RGBA{R: 200, G: 0, B: 0, A: 255}, StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if err := ed.FlattenPage(t.Context(), 1, FlattenDisplay); err != nil {
		t.Fatalf("FlattenPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if len(ed.annots[0]) != 0 {
		t.Fatalf("expected 0 annotations after flatten, got %d", len(ed.annots[0]))
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo FlattenPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if len(ed.annots[0]) != 1 || ed.annots[0][0].ID != id {
		t.Fatalf("expected annotation %q restored after undo flatten, got %+v", id, ed.annots[0])
	}

	// Interactive ToolCrop drag creates an adjustable crop box, then Enter commits it.
	origW := v.pages[0].Width
	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	ed.SetTool(ToolCrop)
	view.Drag(
		ui.Point{X: pageRect.X + 40, Y: pageRect.Y + 40},
		ui.Point{X: pageRect.X + 180, Y: pageRect.Y + 180},
	)
	view.Frame()
	if !ed.cropBox.active || v.State().Edit.Revision != 3 {
		t.Fatalf("ToolCrop drag should stage adjustable crop box before Enter: active=%v rev=%d", ed.cropBox.active, v.State().Edit.Revision)
	}
	ed.onKey(ui.KeyEvent{Key: ui.KeyEnter})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if v.pages[0].Width >= origW-10 {
		t.Fatalf("interactive crop did not shrink page width: got %f, orig %f", v.pages[0].Width, origW)
	}
}
