package pdf

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestEditDeletePagesDuringNavigationAndBackwardFind(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 4)

	// Start a search match on page 4 and set a pending navigation targeting page 4.
	v.GoToPage(4)
	v.Find(t.Context(), "Hello", FindForward)
	await(t, updates, view, func() bool { return !v.State().Find.Searching && v.State().Find.Page > 0 })
	v.pendingNavigation = &pendingNavigation{page: 3}

	if err := ed.DeletePages(t.Context(), []int{4}); err != nil {
		t.Fatalf("DeletePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().PageCount == 3 })
	if v.pendingNavigation != nil {
		t.Fatal("pendingNavigation should be cleared after structural DeletePages")
	}
	if v.State().Find.Page != 0 {
		t.Fatalf("Find match should be cleared after structural DeletePages, got page %d", v.State().Find.Page)
	}

	// Backward Find must work cleanly without panicking on stale page indices.
	v.Find(t.Context(), "Hello", FindBackward)
	await(t, updates, view, func() bool { return !v.State().Find.Searching && v.State().Find.Page > 0 })
	if p := v.State().Find.Page; p < 1 || p > 3 {
		t.Fatalf("backward Find page = %d, want in [1,3]", p)
	}
}

func TestEditCrossSessionNMUniqueness(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	id1, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 30, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 200, B: 0, A: 255}, Contents: "first",
	})
	if err != nil {
		t.Fatalf("AddAnnotation #1: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })

	var saved bytes.Buffer
	done := false
	ed.Save(t.Context(), &saved, SaveOptions{}, func(saveErr error) {
		if saveErr != nil {
			t.Errorf("Save: %v", saveErr)
		}
		done = true
	})
	await(t, updates, view, func() bool { return done })

	// Reload into a fresh session (simulating reopening the saved PDF).
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })

	id2, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 80, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 100, B: 0, A: 255}, Contents: "second",
	})
	if err != nil {
		t.Fatalf("AddAnnotation #2: %v", err)
	}
	if id1 == id2 {
		t.Fatalf("cross-session annotation IDs collided: %q", id1)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })

	var annots []Annotation
	readDone := false
	ed.ReadAnnotations(t.Context(), 1, func(list []Annotation, err error) {
		if err != nil {
			t.Errorf("ReadAnnotations: %v", err)
		}
		annots = list
		readDone = true
	})
	await(t, updates, view, func() bool { return readDone })
	if len(annots) != 2 {
		t.Fatalf("expected 2 distinct annotations after reload+add, got %d: %+v", len(annots), annots)
	}
}

func TestEditMarkSavedWithConcurrentEditStaysDirty(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 30, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 200, B: 0, A: 255}, Contents: "v1",
	}); err != nil {
		t.Fatalf("AddAnnotation v1: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && v.State().Edit.Dirty })

	var buf1 bytes.Buffer
	save1Done := false
	saveID1 := ed.Save(t.Context(), &buf1, SaveOptions{}, func(err error) {
		if err != nil {
			t.Errorf("Save #1: %v", err)
		}
		save1Done = true
	})
	if saveID1 == 0 {
		t.Fatal("Save #1 returned 0")
	}

	// Queue a second edit before save1 completes.
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 90, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 100, G: 200, B: 0, A: 255}, Contents: "v2",
	}); err != nil {
		t.Fatalf("AddAnnotation v2: %v", err)
	}
	await(t, updates, view, func() bool { return save1Done && v.State().Edit.Revision == 2 })

	// Marking saveID1 saved must NOT clear Dirty because v2 landed after saveID1.
	ed.MarkSaved(saveID1)
	if !v.State().Edit.Dirty {
		t.Fatal("MarkSaved(saveID1) cleared Dirty despite newer edit v2")
	}

	var buf2 bytes.Buffer
	save2Done := false
	saveID2 := ed.Save(t.Context(), &buf2, SaveOptions{}, func(err error) {
		if err != nil {
			t.Errorf("Save #2: %v", err)
		}
		save2Done = true
	})
	await(t, updates, view, func() bool { return save2Done })
	ed.MarkSaved(saveID2)
	await(t, updates, view, func() bool { return !v.State().Edit.Dirty })
}

func TestEditAsyncCallbacksAlwaysInvoked(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 2)

	// Cancel / supersede with a new OpenDocument load: all in-flight callbacks must fire.
	var saveErr, exportErr, annotErr, formErr, metaErr error
	var saveCalled, exportCalled, annotCalled, formCalled, metaCalled bool

	ctx, cancel := context.WithCancel(t.Context())
	var b1, b2 bytes.Buffer
	sID := ed.Save(ctx, &b1, SaveOptions{}, func(err error) { saveErr, saveCalled = err, true })
	eID := ed.ExportPages(ctx, &b2, []int{1}, SaveOptions{}, func(err error) { exportErr, exportCalled = err, true })
	aID := ed.ReadAnnotations(ctx, 1, func(_ []Annotation, err error) { annotErr, annotCalled = err, true })
	fID := ed.ReadFormFields(ctx, 1, func(_ []FormField, err error) { formErr, formCalled = err, true })
	mID := v.ReadMetadata(ctx, func(_ DocumentMetadata, err error) { metaErr, metaCalled = err, true })
	if sID == 0 || eID == 0 || aID == 0 || fID == 0 || mID == 0 {
		t.Fatalf("expected non-zero request IDs, got %d %d %d %d %d", sID, eID, aID, fID, mID)
	}
	cancel()
	// Also switch document immediately to test document-switch draining.
	v.LoadBytes(t.Context(), samplePDF(1), OpenDocument)

	await(t, updates, view, func() bool {
		return saveCalled && exportCalled && annotCalled && formCalled && metaCalled
	})
	// Because the requests were canceled immediately (or superseded), every callback must have been delivered.
	_ = saveErr
	_ = exportErr
	_ = annotErr
	_ = formErr
	_ = metaErr
}

func TestEditPatchAndFormValueIsolation(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:        AnnotationInk,
		Strokes:     [][]PagePoint{{{X: 20, Y: 20}, {X: 80, Y: 60}}},
		Color:       RGBA{R: 20, G: 20, B: 20, A: 255},
		StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation ink: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })

	strokes := [][]PagePoint{{{X: 30, Y: 30}, {X: 120, Y: 90}}}
	contents := "original"
	if err := ed.UpdateAnnotation(t.Context(), 1, id, AnnotationPatch{
		Strokes:  &strokes,
		Contents: &contents,
	}); err != nil {
		t.Fatalf("UpdateAnnotation: %v", err)
	}
	// Mutate caller's slice and pointer immediately after enqueueing.
	strokes[0][0].X = 999
	contents = "mutated"

	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	var got []Annotation
	done := false
	ed.ReadAnnotations(t.Context(), 1, func(list []Annotation, err error) {
		got, done = list, true
	})
	await(t, updates, view, func() bool { return done })
	if len(got) != 1 || got[0].Contents != "original" {
		t.Fatalf("caller mutation leaked into UpdateAnnotation: %+v", got)
	}
}

func TestEditHistoryEvictionPreservesCleanState(t *testing.T) {
	h := newEditHistory(maxUndoHistory)
	// Push 10 entries, mark seq 10 as saved, then push maxUndoHistory more
	// so the oldest surviving entry has seq == 11 and baseSeq becomes 10 (the saved state).
	for range 10 {
		h.push(historyOp{})
	}
	h.recordSave(1)
	h.markSaved(1)
	if h.dirty() {
		t.Fatal("history should be clean immediately after markSaved")
	}
	for range maxUndoHistory {
		h.push(historyOp{})
	}
	if !h.dirty() {
		t.Fatal("history should be dirty after pushing more edits")
	}
	// Undo all maxUndoHistory entries -> cursor returns to 0, where currentSeq == baseSeq == 10 == savedSeq!
	for h.canUndo() {
		_, ok := h.peekUndo()
		if !ok {
			t.Fatal("peekUndo failed")
		}
		h.commitUndo()
	}
	if h.dirty() {
		t.Fatalf("undoing back to evicted baseSeq (savedSeq=%d, baseSeq=%d) should be clean", h.savedSeq, h.baseSeq)
	}
}

func TestEditLineCircleImageAndDuplicate(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	// 1. Add Line and Circle directly via API.
	lineID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:        AnnotationLine,
		LineStart:   PagePoint{X: 30, Y: 50},
		LineEnd:     PagePoint{X: 160, Y: 80},
		Color:       RGBA{R: 20, G: 120, B: 40, A: 255},
		StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation line: %v", err)
	}
	circleID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:        AnnotationCircle,
		Rect:        PageRect{X: 40, Y: 100, W: 80, H: 60},
		Color:       RGBA{R: 200, G: 30, B: 30, A: 255},
		FillColor:   RGBA{R: 200, G: 30, B: 30, A: 80},
		HasFill:     true,
		StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation circle: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })

	// 2. Stage PNG image and place it interactively via ToolImage.
	img := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		for y := range 20 {
			img.SetNRGBA(x, y, color.NRGBA{R: 30, G: 90, B: 210, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := ed.SetPendingImage(ImageInsertSpec{Data: pngBuf.Bytes()}); err != nil {
		t.Fatalf("SetPendingImage: %v", err)
	}
	if !v.State().Edit.HasPendingImage || v.State().Edit.Tool != ToolImage {
		t.Fatalf("expected HasPendingImage & ToolImage, got %+v", v.State().Edit)
	}
	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	px, py := v.pageToViewPoint(0, PagePoint{X: 120, Y: 220}, pageRect)
	view.ClickAt(ui.Point{X: px, Y: py})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if v.State().Edit.HasPendingImage || v.State().Edit.Tool != ToolSelect {
		t.Fatalf("ToolImage should commit and return to ToolSelect, got %+v", v.State().Edit)
	}

	// 3. Duplicate the selected circle annotation.
	ed.SelectAnnotation(circleID)
	dupID, err := ed.DuplicateSelected(t.Context())
	if err != nil {
		t.Fatalf("DuplicateSelected: %v", err)
	}
	if dupID == "" || dupID == circleID {
		t.Fatalf("unexpected duplicate ID: %q", dupID)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })

	// 4. Save, reload, and verify all 4 annotations survive.
	var saved bytes.Buffer
	done := false
	ed.Save(t.Context(), &saved, SaveOptions{}, func(err error) {
		if err != nil {
			t.Errorf("Save: %v", err)
		}
		done = true
	})
	await(t, updates, view, func() bool { return done })
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })

	var list []Annotation
	readDone := false
	ed.ReadAnnotations(t.Context(), 1, func(a []Annotation, err error) {
		list, readDone = a, true
	})
	await(t, updates, view, func() bool { return readDone })
	if len(list) != 4 {
		t.Fatalf("expected 4 annotations after save/reload, got %d: %+v", len(list), list)
	}
	kinds := map[AnnotationKind]int{}
	for _, a := range list {
		kinds[a.Kind]++
	}
	if kinds[AnnotationLine] != 1 || kinds[AnnotationCircle] != 2 || kinds[AnnotationImage] != 1 {
		t.Fatalf("unexpected reopened kinds %+v (lineID=%s)", kinds, lineID)
	}
}

func TestViewerReadMetadata(t *testing.T) {
	v, _, view, updates := newEditableTestViewer(t, 1)
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] >>\nendobj\n",
		"4 0 obj\n<< /Title (MyGo Manual) /Author (Tester) >>\nendobj\n",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = b.Len()
		b.WriteString(obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R /Info 4 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)

	v.LoadBytes(t.Context(), b.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })

	var got DocumentMetadata
	done := false
	if id := v.ReadMetadata(t.Context(), func(m DocumentMetadata, err error) {
		if err != nil {
			t.Errorf("ReadMetadata: %v", err)
		}
		got, done = m, true
	}); id == 0 {
		t.Fatal("ReadMetadata returned 0")
	}
	await(t, updates, view, func() bool { return done })
	if got.Title != "MyGo Manual" || got.Author != "Tester" {
		t.Fatalf("unexpected metadata: %+v", got)
	}
}

func TestEditFormSelectAllCopyPaste(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil && len(ed.formFields[0]) == 2 })

	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	tx, ty := v.pageToViewPoint(0, PagePoint{X: 120, Y: 85}, pageRect)
	view.ClickAt(ui.Point{X: tx, Y: ty})
	await(t, updates, view, func() bool { return ed.formTextFocused })

	// Trigger SelectAll + Copy via keyboard shortcuts on the tester.
	view.Key(ui.Cmd, ui.KeyA)
	view.Key(ui.Cmd, ui.KeyC)
	// Drain worker tasks so SelectAll + Copy finish.
	var fields []FormField
	done := false
	ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, done = f, true
	})
	await(t, updates, view, func() bool { return done })
	if len(fields) == 0 || !strings.Contains(fields[0].Value, "Alice") {
		t.Fatalf("unexpected initial form field value: %+v", fields)
	}

	// Replace selected text via TextInputClient (simulating paste/IME replace of the Cmd+A selection).
	prevRev := v.State().Edit.Revision
	client := viewerCommandClient{v: v}
	client.ReplaceText(nil, "Bob")
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	ed.blurFormFocus()

	done = false
	ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, done = f, true
	})
	await(t, updates, view, func() bool { return done })
	if len(fields) == 0 || fields[0].Value != "Bob" {
		t.Fatalf("Cmd+A + ReplaceText failed to replace whole field: %+v", fields)
	}
}

func blankTestPDF(w, h float32) []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		fmt.Sprintf("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.0f %.0f] >>\nendobj\n", w, h),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = b.Len()
		b.WriteString(obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return b.Bytes()
}

func shapeBoundsInRect(img *image.RGBA, area image.Rectangle) image.Rectangle {
	minX, minY := area.Max.X, area.Max.Y
	maxX, maxY := -1, -1
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if c.R > 160 && c.G < 120 && c.B < 120 {
				minX = min(minX, x)
				minY = min(minY, y)
				maxX = max(maxX, x)
				maxY = max(maxY, y)
			}
		}
	}
	if maxX < minX {
		return image.Rectangle{}
	}
	return image.Rect(minX, minY, maxX+1, maxY+1)
}

func absDiff(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

func TestEditVisualPreviewParityAndNoFlash(t *testing.T) {
	// 1. Verify HighlightSelection arms an immediate pending overlay so there is
	// no blank/unmarked frame between releasing the mouse and PDFium re-rendering.
	t.Run("HighlightNoFlash", func(t *testing.T) {
		v, ed, view, updates := newEditableTestViewer(t, 1)
		await(t, updates, view, func() bool { return v.metadata[0].data != nil && len(v.metadata[0].data.Chars) >= 5 })
		v.selection = textRange{First: textPoint{Page: 0, Index: 0}, Last: textPoint{Page: 0, Index: 4}}
		v.hasSelection = true

		id, err := ed.HighlightSelection(t.Context(), MarkupHighlight, RGBA{})
		if err != nil {
			t.Fatalf("HighlightSelection: %v", err)
		}
		if v.hasSelection {
			t.Fatal("HighlightSelection should clear text selection")
		}
		ov, ok := ed.findPendingOverlay(0, id)
		if !ok || len(ov.annot.Quads) == 0 {
			t.Fatalf("HighlightSelection did not arm immediate pending overlay: ok=%v quads=%d", ok, len(ov.annot.Quads))
		}
		// Immediately after mouse-up (before PDFium finishes re-rendering), the page
		// must already display yellow highlight pixels with zero blank frame.
		view.Frame()
		img0 := view.Image()
		pageRect, _ := view.Find("Page 1")
		hasYellow := func(img *image.RGBA) bool {
			for y := int(pageRect.Y) + 2; y < int(pageRect.Y+pageRect.H)-2; y++ {
				for x := int(pageRect.X) + 2; x < int(pageRect.X+pageRect.W)-2; x++ {
					c := img.RGBAAt(x, y)
					if c.R > 220 && c.G > 200 && c.B < 200 {
						return true
					}
				}
			}
			return false
		}
		if !hasYellow(img0) {
			t.Fatal("HighlightSelection did not paint immediate pending highlight on frame 0")
		}
		await(t, updates, view, func() bool {
			return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= ov.targetRev
		})
		view.Frame()
		if len(ed.pendingOverlays) != 0 {
			t.Fatalf("pending overlay did not clear after highlight raster landed: %+v", ed.pendingOverlays)
		}
		if !hasYellow(view.Image()) {
			t.Fatal("committed highlight missing yellow pixels after PDFium render")
		}
	})

	// 2. Verify geometric tools (Rect, Circle, Line, Arrow) match between live drag
	// preview and final PDFium render, and that Line drags along the true diagonal.
	shapes := []struct {
		name string
		tool Tool
	}{
		{"Rect", ToolRect},
		{"Circle", ToolCircle},
		{"Line", ToolLine},
		{"Arrow", ToolArrow},
	}
	for _, tc := range shapes {
		t.Run(tc.name, func(t *testing.T) {
			v, ed, view, updates := newEditableTestViewer(t, 1)
			v.LoadBytes(t.Context(), blankTestPDF(300, 400), OpenDocument)
			await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
			view.Frame()

			pageRect, ok := view.Find("Page 1")
			if !ok {
				t.Fatal("Page 1 not found")
			}
			// Inset by 2px so page border/shadow is excluded.
			area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)

			ed.SetTool(tc.tool)
			ed.SetToolStyle(ToolStyle{Color: RGBA{R: 220, G: 30, B: 30, A: 255}, StrokeWidth: 3})
			x0, y0 := float32(60), float32(80)
			x1, y1 := float32(200), float32(180)
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: x0, Y: y0, Window: ui.Point{X: pageRect.X + x0, Y: pageRect.Y + y0}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: x1, Y: y1, Window: ui.Point{X: pageRect.X + x1, Y: pageRect.Y + y1}, Button: 0})
			view.Frame()
			previewImg := view.Image()
			previewBox := shapeBoundsInRect(previewImg, area)
			if previewBox.Empty() {
				t.Fatalf("%s drag preview rendered no pixels", tc.name)
			}
			if tc.tool == ToolLine {
				// Diagonal midpoint must be drawn (rules out horizontal/vertical-only p.Line).
				midX, midY := int(pageRect.X+(x0+x1)/2), int(pageRect.Y+(y0+y1)/2)
				foundMid := false
				for dy := -2; dy <= 2; dy++ {
					for dx := -2; dx <= 2; dx++ {
						c := previewImg.RGBAAt(midX+dx, midY+dy)
						if c.R > 150 && c.G < 120 && c.B < 120 {
							foundMid = true
						}
					}
				}
				if !foundMid {
					t.Fatalf("ToolLine drag preview did not draw diagonal midpoint (%d,%d); box=%v", midX, midY, previewBox)
				}
			}

			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: x1, Y: y1, Window: ui.Point{X: pageRect.X + x1, Y: pageRect.Y + y1}, Button: 0})
			view.Frame()
			lingerBox := shapeBoundsInRect(view.Image(), area)
			if lingerBox != previewBox {
				t.Fatalf("%s linger overlay shifted from drag preview: preview=%v linger=%v", tc.name, previewBox, lingerBox)
			}

			await(t, updates, view, func() bool {
				return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			if len(ed.pendingOverlays) != 0 {
				t.Fatalf("%s pending overlay did not clear after PDFium render", tc.name)
			}
			finalBox := shapeBoundsInRect(view.Image(), area)
			t.Logf("%s preview=%v final=%v", tc.name, previewBox, finalBox)
			if absDiff(previewBox.Min.X, finalBox.Min.X) > 2 || absDiff(previewBox.Min.Y, finalBox.Min.Y) > 2 ||
				absDiff(previewBox.Max.X, finalBox.Max.X) > 2 || absDiff(previewBox.Max.Y, finalBox.Max.Y) > 2 {
				t.Fatalf("%s deformed/shifted after release: preview=%v final=%v", tc.name, previewBox, finalBox)
			}
		})
	}
}

func countChangedPixelsOutside(a, b *image.RGBA, region, exclude image.Rectangle) int {
	changed := 0
	for y := region.Min.Y; y < region.Max.Y; y++ {
		for x := region.Min.X; x < region.Max.X; x++ {
			if image.Pt(x, y).In(exclude) {
				continue
			}
			ca, cb := a.RGBAAt(x, y), b.RGBAAt(x, y)
			if absDiff(int(ca.R), int(cb.R)) > 2 || absDiff(int(ca.G), int(cb.G)) > 2 || absDiff(int(ca.B), int(cb.B)) > 2 {
				changed++
			}
		}
	}
	return changed
}

func TestEditNoPageJitterOnRelease(t *testing.T) {
	sampleBytes, err := os.ReadFile(filepath.Join("..", "examples", "viewer", "sample.pdf"))
	if err != nil {
		t.Fatalf("read sample.pdf: %v", err)
	}
	for _, tc := range []struct {
		name  string
		fit   Fit
		zoom  float32
		scale float32
	}{
		{"FitPage_2x", FitPage, 1.0, 2.0},
		{"FitWidth_TileMode_2x", FitWidth, 1.8, 2.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader := testEngine(t)
			updates := make(chan func(), 64)
			v := newViewer(func(fn func()) { updates <- fn }, loader)
			v.options.Editable = true
			v.editor = newEditor(v)
			v.SetFit(tc.fit)
			t.Cleanup(func() {
				v.Close()
				<-v.Done()
			})
			view := ui.NewTester(func() { v.View() }, 860, 660)
			view.SetScale(tc.scale)
			t.Cleanup(func() { view.Close() })
			view.Frame()
			v.LoadBytes(t.Context(), sampleBytes, OpenDocument)
			await(t, updates, view, func() bool {
				return v.document != 0 && v.cache[0].frame != nil && v.metadata[0].data != nil &&
					v.cache[0].frame.key.Size.X >= int(v.layout.page(0).W*tc.scale)-2
			})
			if tc.zoom != 1 {
				v.SetZoom(tc.zoom)
				view.Frame()
				await(t, updates, view, func() bool {
					return len(v.tileKeysForPage(0)) > 0 && v.tilesCoverViewport(0, v.layout.page(0))
				})
			}
			view.Frame()
			pageRect, ok := view.Find("Page 1")
			if !ok {
				t.Fatal("Page 1 not found")
			}
			t.Logf("%s pageRect=%v tiles=%d tilePreviews=%d frame=%v",
				tc.name, pageRect, len(v.tileKeysForPage(0)), len(v.tilePreviews[0]), v.cache[0].frame.key)

			ed := v.Editor()
			ed.SetTool(ToolRect)
			ed.SetToolStyle(ToolStyle{Color: RGBA{R: 220, G: 30, B: 30, A: 255}, StrokeWidth: 2})
			baseX := max(float32(40), pageRect.X+80)
			baseY := max(float32(40), pageRect.Y+100)
			p0 := ui.Point{X: baseX, Y: baseY}
			p1 := ui.Point{X: baseX + 120, Y: baseY + 80}
			view.Press(p0, 0)
			view.MoveTo(p1)
			view.Frame()
			imgBefore := view.Image()
			rectBefore, _ := view.Find("Page 1")

			// Release and capture EVERY intermediate frame until final rev lands.
			view.Release(p1)
			view.Frame()
			imgRelease := view.Image()
			rectRelease, _ := view.Find("Page 1")

			// Area of the entire rendered image (in physical pixels = DIP * scale).
			sc := int(tc.scale)
			viewBox := imgBefore.Bounds()
			// Exclude the drawn rectangle area + generous margin.
			excl := image.Rect(int(p0.X)*sc-20, int(p0.Y)*sc-20, int(p1.X)*sc+20, int(p1.Y)*sc+20)

			if diff := countChangedPixelsOutside(imgBefore, imgRelease, viewBox, excl); diff > 0 {
				t.Errorf("frame after release changed %d pixels outside shape! rectBefore=%v rectRelease=%v", diff, rectBefore, rectRelease)
			}

			// Step through worker updates one by one and check EVERY frame!
			step := 0
			for len(ed.pendingOverlays) > 0 || v.State().Edit.Revision < 1 {
				select {
				case fn := <-updates:
					fn()
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out at step %d: rev=%d pending=%d", step, v.State().Edit.Revision, len(ed.pendingOverlays))
				}
				view.Frame()
				step++
				imgStep := view.Image()
				rectStep, _ := view.Find("Page 1")
				diff := countChangedPixelsOutside(imgBefore, imgStep, viewBox, excl)
				t.Logf("step %d: rev=%d pending=%d tiles=%d tilePreviews=%d rect=%v diffOutside=%d",
					step, v.State().Edit.Revision, len(ed.pendingOverlays), len(v.tileKeysForPage(0)), len(v.tilePreviews[0]), rectStep, diff)
				if diff > 0 {
					t.Errorf("step %d changed %d pixels outside shape!", step, diff)
				}
				if step > 50 {
					t.Fatal("too many steps")
				}
			}
		})
	}
}

func TestEditDiagnoseAllReleaseTransitions(t *testing.T) {
	sampleBytes, err := os.ReadFile(filepath.Join("..", "examples", "viewer", "sample.pdf"))
	if err != nil {
		t.Fatalf("read sample.pdf: %v", err)
	}

	// Subtest A: Highlight via real Press/Move/Release on sample.pdf at 2x FitPage & 2x TileMode (with fractional scroll).
	for _, tc := range []struct {
		name    string
		fit     Fit
		zoom    float32
		scrollY float32
	}{
		{"Highlight_FitPage_2x", FitPage, 1.0, 0},
		{"Highlight_TileMode_2x_FracScroll", FitWidth, 1.8, 73.3},
		{"MoveRect_FitPage_2x", FitPage, 1.0, 0},
		{"MoveRect_TileMode_2x_FracScroll", FitWidth, 1.8, 73.3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader := testEngine(t)
			updates := make(chan func(), 64)
			v := newViewer(func(fn func()) { updates <- fn }, loader)
			v.options.Editable = true
			v.editor = newEditor(v)
			v.SetFit(tc.fit)
			t.Cleanup(func() { v.Close(); <-v.Done() })
			view := ui.NewTester(func() { v.View() }, 860, 660)
			view.SetScale(2.0)
			t.Cleanup(func() { view.Close() })
			view.Frame()
			v.LoadBytes(t.Context(), sampleBytes, OpenDocument)
			await(t, updates, view, func() bool {
				return v.document != 0 && v.cache[0].frame != nil && v.metadata[0].data != nil &&
					v.cache[0].frame.key.Size.X >= int(v.layout.page(0).W*2.0)-2
			})
			if tc.zoom != 1 {
				v.SetZoom(tc.zoom)
				if tc.scrollY > 0 {
					v.setScroll(33.7, tc.scrollY)
				}
				view.Frame()
				await(t, updates, view, func() bool {
					return len(v.tileKeysForPage(0)) > 0 && v.tilesCoverViewport(0, v.layout.page(0))
				})
			}
			view.Frame()
			ed := v.Editor()
			pageRect, _ := view.Find("Page 1")

			if strings.HasPrefix(tc.name, "Highlight_") {
				// Find first text line bounds on page 0.
				data := v.metadata[0].data
				if len(data.Chars) < 10 {
					t.Fatal("too few chars")
				}
				c0 := data.Chars[0]
				c1 := data.Chars[min(12, len(data.Chars)-1)]
				p0 := ui.Point{X: pageRect.X + c0.X*pageRect.W + 1, Y: pageRect.Y + (c0.Y+c0.H/2)*pageRect.H}
				p1 := ui.Point{X: pageRect.X + (c1.X+c1.W)*pageRect.W, Y: pageRect.Y + (c1.Y+c1.H/2)*pageRect.H}
				ed.SetTool(ToolHighlight)
				view.Press(p0, 0)
				view.MoveTo(p1)
				view.Frame()
				excl := image.Rect(int(min(p0.X, p1.X))*2-40, int(min(p0.Y, p1.Y))*2-40, int(max(p0.X, p1.X))*2+40, int(max(p0.Y, p1.Y))*2+40)

				view.Release(p1)
				view.Frame()
				imgRel := view.Image()
				step := 0
				for len(ed.pendingOverlays) > 0 || v.State().Edit.Revision < 1 {
					fn := <-updates
					fn()
					view.Frame()
					step++
					if len(ed.pendingOverlays) > 0 {
						// While waiting for the new-revision raster, zero pixels outside the
						// highlight may shift (guards against tilePreview sub-pixel wobble).
						if diff := countChangedPixelsOutside(imgRel, view.Image(), imgRel.Bounds(), excl); diff > 0 {
							t.Fatalf("%s step %d shifted %d pixels while waiting for updated raster", tc.name, step, diff)
						}
					}
					if step > 40 {
						t.Fatal("too many steps")
					}
				}
				return
			}

			// MoveRect: create rect, wait, then drag-move and verify zero background shift.
			r := PageRect{X: 120, Y: 120, W: 80, H: 50}
			if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
				Kind: AnnotationRect, Rect: r, Color: RGBA{R: 220, G: 30, B: 30, A: 255}, StrokeWidth: 2,
			}); err != nil {
				t.Fatal(err)
			}
			await(t, updates, view, func() bool {
				if v.State().Edit.Revision < 1 || len(ed.annots[0]) == 0 {
					return false
				}
				if tc.zoom != 1 {
					keys := v.tileKeysForPage(0)
					return len(keys) > 0 && keys[0].Revision >= 1 && v.tilesCoverViewport(0, v.layout.page(0))
				}
				return v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			ed.SetTool(ToolSelect)
			vrOrig := v.pageToViewRect(0, r, pageRect)
			sx, sy := vrOrig.X+8, vrOrig.Y+8
			p0 := ui.Point{X: sx, Y: sy}
			p1 := ui.Point{X: sx + 40, Y: sy + 30}
			excl := image.Rect(
				int(vrOrig.X-24)*2,
				int(vrOrig.Y-24)*2,
				int(vrOrig.X+vrOrig.W+64)*2,
				int(vrOrig.Y+vrOrig.H+54)*2,
			)

			view.Press(p0, 0)
			view.MoveTo(p1)
			view.Frame()
			view.Release(p1)
			view.Frame()
			var baseline *image.RGBA
			step := 0
			for len(ed.pendingOverlays) > 0 || v.State().Edit.Revision < 2 {
				fn := <-updates
				fn()
				view.Frame()
				step++
				cur := view.Image()
				if ed.dragBase.ready() {
					if baseline == nil {
						baseline = cur
					} else if diff := countChangedPixelsOutside(baseline, cur, cur.Bounds(), excl); diff > 0 {
						t.Fatalf("%s step %d shifted %d pixels during dragBase transition", tc.name, step, diff)
					}
				} else if baseline != nil {
					// Transition from tile-patched dragBase to final Rev 2 tiles must shift 0 pixels outside shape.
					if diff := countChangedPixelsOutside(baseline, cur, cur.Bounds(), excl); diff > 0 {
						minX, minY, maxX, maxY := cur.Bounds().Max.X, cur.Bounds().Max.Y, -1, -1
						for y := cur.Bounds().Min.Y; y < cur.Bounds().Max.Y; y++ {
							for x := cur.Bounds().Min.X; x < cur.Bounds().Max.X; x++ {
								if image.Pt(x, y).In(excl) {
									continue
								}
								ca, cb := baseline.RGBAAt(x, y), cur.RGBAAt(x, y)
								if absDiff(int(ca.R), int(cb.R)) > 2 || absDiff(int(ca.G), int(cb.G)) > 2 || absDiff(int(ca.B), int(cb.B)) > 2 {
									minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
								}
							}
						}
						t.Fatalf("%s final step %d shifted %d pixels from dragBase to final raster (excl=%v diffBox=(%d,%d)-(%d,%d))",
							tc.name, step, diff, excl, minX, minY, maxX, maxY)
					}
				}
				if step > 40 {
					t.Fatal("too many steps")
				}
			}
		})
	}
}

func TestEditInlineTextBoxAlignment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		w, h     float32
		fit      Fit
		dragFrom ui.Point
		dragTo   ui.Point
		text     string
	}{
		{"FitPage_SingleLine", 860, 660, FitPage, ui.Point{X: 80, Y: 100}, ui.Point{X: 240, Y: 150}, "HELLO"},
		{"FitPage_MultiLine", 860, 660, FitPage, ui.Point{X: 80, Y: 100}, ui.Point{X: 240, Y: 180}, "HELLO\nWORLD"},
		{"FitPage_RightEdgeSmall", 860, 660, FitPage, ui.Point{X: 390, Y: 100}, ui.Point{X: 430, Y: 118}, "EDGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader := testEngine(t)
			updates := make(chan func(), 64)
			v := newViewer(func(fn func()) { updates <- fn }, loader)
			v.options.Editable = true
			v.editor = newEditor(v)
			v.SetFit(tc.fit)
			t.Cleanup(func() { v.Close(); <-v.Done() })
			view := ui.NewTester(func() { v.View() }, tc.w, tc.h)
			t.Cleanup(func() { view.Close() })
			view.Frame()
			v.LoadBytes(t.Context(), blankTestPDF(595, 842), OpenDocument)
			await(t, updates, view, func() bool { return v.document != 0 && v.cache[0].frame != nil })
			view.Frame()

			pageRect, ok := view.Find("Page 1")
			if !ok {
				t.Fatal("Page 1 not found")
			}
			area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)

			ed := v.Editor()
			ed.SetTool(ToolTextBox)
			ed.SetToolStyle(ToolStyle{Color: RGBA{R: 220, G: 20, B: 20, A: 255}, FontSize: 16})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: tc.dragFrom.X, Y: tc.dragFrom.Y, Window: ui.Point{X: pageRect.X + tc.dragFrom.X, Y: pageRect.Y + tc.dragFrom.Y}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: tc.dragTo.X, Y: tc.dragTo.Y, Window: ui.Point{X: pageRect.X + tc.dragTo.X, Y: pageRect.Y + tc.dragTo.Y}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: tc.dragTo.X, Y: tc.dragTo.Y, Window: ui.Point{X: pageRect.X + tc.dragTo.X, Y: pageRect.Y + tc.dragTo.Y}, Button: 0})
			view.Frame()
			if !ed.inlineEdit.active {
				t.Fatal("inlineEdit not active")
			}
			ed.inlineEdit.signal.Set(tc.text)
			view.Frame()
			inlineBox := shapeBoundsInRect(view.Image(), area)

			ed.commitInlineText()
			view.Frame()
			previewBox := shapeBoundsInRect(view.Image(), area)

			await(t, updates, view, func() bool {
				return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			finalBox := shapeBoundsInRect(view.Image(), area)

			t.Logf("%s: inline=%v preview=%v final=%v (scale=%.3f)", tc.name, inlineBox, previewBox, finalBox, v.layout.Scale)
			if absDiff(inlineBox.Min.X, finalBox.Min.X) > 2 || absDiff(inlineBox.Min.Y, finalBox.Min.Y) > 2 ||
				absDiff(inlineBox.Max.Y, finalBox.Max.Y) > 3 {
				t.Errorf("%s shifted: inline=%v preview=%v final=%v", tc.name, inlineBox, previewBox, finalBox)
			}
		})
	}
}

func TestEditSystematicVisualAudit(t *testing.T) {
	// 1. ToolInk preview vs PDFium render at StrokeWidth = 2 and StrokeWidth = 6.
	for _, sw := range []float32{2, 6} {
		t.Run(fmt.Sprintf("Ink_sw%.0f", sw), func(t *testing.T) {
			v, ed, view, updates := newEditableTestViewer(t, 1)
			v.LoadBytes(t.Context(), blankTestPDF(300, 400), OpenDocument)
			await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
			view.Frame()
			pageRect, _ := view.Find("Page 1")
			area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)

			ed.SetTool(ToolInk)
			ed.SetToolStyle(ToolStyle{Color: RGBA{R: 220, G: 20, B: 20, A: 255}, StrokeWidth: sw})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 60, Y: 100, Window: ui.Point{X: pageRect.X + 60, Y: pageRect.Y + 100}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 140, Y: 140, Window: ui.Point{X: pageRect.X + 140, Y: pageRect.Y + 140}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 220, Y: 100, Window: ui.Point{X: pageRect.X + 220, Y: pageRect.Y + 100}, Button: 0})
			view.Frame()
			previewBox := shapeBoundsInRect(view.Image(), area)

			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 220, Y: 100, Window: ui.Point{X: pageRect.X + 220, Y: pageRect.Y + 100}, Button: 0})
			await(t, updates, view, func() bool {
				return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			finalBox := shapeBoundsInRect(view.Image(), area)
			t.Logf("Ink sw=%.0f: preview=%v final=%v", sw, previewBox, finalBox)
			if absDiff(previewBox.Min.X, finalBox.Min.X) > 3 || absDiff(previewBox.Min.Y, finalBox.Min.Y) > 3 ||
				absDiff(previewBox.Max.X, finalBox.Max.X) > 3 || absDiff(previewBox.Max.Y, finalBox.Max.Y) > 3 {
				t.Errorf("Ink sw=%.0f mismatch: preview=%v final=%v", sw, previewBox, finalBox)
			}
		})
	}

	// 2. ToolImage preview vs PDFium render at 0 deg and 90 deg rotation.
	for _, rot := range []int{0, 1} {
		t.Run(fmt.Sprintf("Image_rot%d", rot*90), func(t *testing.T) {
			v, ed, view, updates := newEditableTestViewer(t, 1)
			v.LoadBytes(t.Context(), blankTestPDF(300, 400), OpenDocument)
			await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
			if rot != 0 {
				v.SetRotation(rot)
				view.Frame()
				await(t, updates, view, func() bool { return v.cache[0].frame != nil && v.cache[0].frame.key.Rotation == rot })
			}
			view.Frame()
			pageRect, _ := view.Find("Page 1")
			area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)

			img := image.NewNRGBA(image.Rect(0, 0, 40, 20))
			for x := range 40 {
				for y := range 20 {
					img.SetNRGBA(x, y, color.NRGBA{R: 220, G: 20, B: 20, A: 255})
				}
			}
			if err := ed.SetPendingImage(ImageInsertSpec{Image: img}); err != nil {
				t.Fatal(err)
			}
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 60, Y: 70, Window: ui.Point{X: pageRect.X + 60, Y: pageRect.Y + 70}, Button: 0})
			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 180, Y: 140, Window: ui.Point{X: pageRect.X + 180, Y: pageRect.Y + 140}, Button: 0})
			view.Frame()
			previewBox := shapeBoundsInRect(view.Image(), area)

			ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 180, Y: 140, Window: ui.Point{X: pageRect.X + 180, Y: pageRect.Y + 140}, Button: 0})
			await(t, updates, view, func() bool {
				return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			finalBox := shapeBoundsInRect(view.Image(), area)
			t.Logf("Image rot=%d: preview=%v final=%v", rot*90, previewBox, finalBox)
			if absDiff(previewBox.Min.X, finalBox.Min.X) > 2 || absDiff(previewBox.Min.Y, finalBox.Min.Y) > 2 ||
				absDiff(previewBox.Max.X, finalBox.Max.X) > 2 || absDiff(previewBox.Max.Y, finalBox.Max.Y) > 2 {
				t.Errorf("Image rot=%d mismatch: preview=%v final=%v", rot*90, previewBox, finalBox)
			}
		})
	}

	// 3. ToolUnderline and ToolStrikeout preview vs PDFium render at 0 deg and 90 deg rotation.
	for _, tc := range []struct {
		name string
		mk   MarkupKind
		rot  int
	}{
		{"Underline_rot0", MarkupUnderline, 0},
		{"Underline_rot90", MarkupUnderline, 1},
		{"Strikeout_rot0", MarkupStrikeout, 0},
		{"Strikeout_rot90", MarkupStrikeout, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ed, view, updates := newEditableTestViewer(t, 1)
			await(t, updates, view, func() bool { return v.metadata[0].data != nil && len(v.metadata[0].data.Chars) >= 5 })
			if tc.rot != 0 {
				v.SetRotation(tc.rot)
				view.Frame()
				await(t, updates, view, func() bool { return v.cache[0].frame != nil && v.cache[0].frame.key.Rotation == tc.rot })
			}
			view.Frame()
			pageRect, _ := view.Find("Page 1")
			// Exclude the red left stripe in samplePDF (0..60 pt).
			area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)
			v.selection = textRange{First: textPoint{Page: 0, Index: 0}, Last: textPoint{Page: 0, Index: 4}}
			v.hasSelection = true
			// Use pure green so we only detect the markup stroke.
			green := RGBA{R: 10, G: 200, B: 20, A: 255}
			if _, err := ed.HighlightSelection(t.Context(), tc.mk, green); err != nil {
				t.Fatal(err)
			}
			greenBounds := func(img *image.RGBA) image.Rectangle {
				minX, minY := area.Max.X, area.Max.Y
				maxX, maxY := -1, -1
				for y := area.Min.Y; y < area.Max.Y; y++ {
					for x := area.Min.X; x < area.Max.X; x++ {
						c := img.RGBAAt(x, y)
						if c.G > 140 && c.R < 100 && c.B < 100 {
							minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
						}
					}
				}
				if maxX < minX {
					return image.Rectangle{}
				}
				return image.Rect(minX, minY, maxX+1, maxY+1)
			}
			view.Frame()
			previewBox := greenBounds(view.Image())
			await(t, updates, view, func() bool {
				return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
			})
			view.Frame()
			finalBox := greenBounds(view.Image())
			t.Logf("%s: preview=%v final=%v", tc.name, previewBox, finalBox)
			if previewBox.Empty() || finalBox.Empty() {
				t.Fatalf("%s empty box: preview=%v final=%v", tc.name, previewBox, finalBox)
			}
			if absDiff(previewBox.Min.X, finalBox.Min.X) > 4 || absDiff(previewBox.Min.Y, finalBox.Min.Y) > 4 ||
				absDiff(previewBox.Max.X, finalBox.Max.X) > 4 || absDiff(previewBox.Max.Y, finalBox.Max.Y) > 4 {
				t.Errorf("%s mismatch: preview=%v final=%v", tc.name, previewBox, finalBox)
			}
		})
	}

	// 4. TextBox CJK alignment (if system CJK TTF is available) and 24pt font size.
	t.Run("TextBox_CJK_And_24pt", func(t *testing.T) {
		fontPath := findSystemCJKFont()
		var fontBytes []byte
		if fontPath != "" {
			fontBytes, _ = os.ReadFile(fontPath)
		}
		v, ed, view, updates := newEditableTestViewer(t, 1)
		if len(fontBytes) > 0 {
			v.options.FontResolver = func(_, _ string) ([]byte, error) { return fontBytes, nil }
		}
		v.LoadBytes(t.Context(), blankTestPDF(595, 842), OpenDocument)
		await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
		view.Frame()
		pageRect, _ := view.Find("Page 1")
		area := image.Rect(int(pageRect.X)+2, int(pageRect.Y)+2, int(pageRect.X+pageRect.W)-2, int(pageRect.Y+pageRect.H)-2)

		ed.SetTool(ToolTextBox)
		ed.SetToolStyle(ToolStyle{Color: RGBA{R: 220, G: 20, B: 20, A: 255}, FontSize: 24})
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 60, Y: 80, Window: ui.Point{X: pageRect.X + 60, Y: pageRect.Y + 80}, Button: 0})
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 260, Y: 160, Window: ui.Point{X: pageRect.X + 260, Y: pageRect.Y + 160}, Button: 0})
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 260, Y: 160, Window: ui.Point{X: pageRect.X + 260, Y: pageRect.Y + 160}, Button: 0})
		view.Frame()
		sampleText := "ABC 24pt"
		if len(fontBytes) > 0 {
			sampleText = "你好世界"
		}
		ed.inlineEdit.signal.Set(sampleText)
		view.Frame()
		inlineBox := shapeBoundsInRect(view.Image(), area)
		ed.commitInlineText()
		view.Frame()
		previewBox := shapeBoundsInRect(view.Image(), area)
		await(t, updates, view, func() bool {
			return v.State().Edit.Revision == 1 && v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= 1
		})
		view.Frame()
		finalBox := shapeBoundsInRect(view.Image(), area)
		t.Logf("TextBox %q (24pt): inline=%v preview=%v final=%v", sampleText, inlineBox, previewBox, finalBox)
		if absDiff(inlineBox.Min.X, finalBox.Min.X) > 3 || absDiff(inlineBox.Min.Y, finalBox.Min.Y) > 4 {
			t.Errorf("TextBox %q shifted: inline=%v preview=%v final=%v", sampleText, inlineBox, previewBox, finalBox)
		}
	})

	// 5. Dragging an Arrow near the left edge of a page must not snap/jump sideways.
	t.Run("ArrowNearPageEdgeNoJumpOnDrag", func(t *testing.T) {
		v, ed, view, updates := newEditableTestViewer(t, 1)
		v.LoadBytes(t.Context(), blankTestPDF(300, 400), OpenDocument)
		await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })
		view.Frame()
		id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
			Kind: AnnotationArrow, LineStart: PagePoint{X: 3, Y: 100}, LineEnd: PagePoint{X: 80, Y: 100},
			Color: RGBA{R: 220, G: 20, B: 20, A: 255}, StrokeWidth: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 })
		a := ed.annots[0][0]
		ed.SetTool(ToolSelect)
		ed.SelectAnnotation(id)
		bounds := v.layout.page(0)
		local := ui.Rect{W: bounds.W, H: bounds.H}
		sx, sy := v.pageToViewPoint(0, PagePoint{X: 40, Y: 100}, local)
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: sx, Y: sy, Window: ui.Point{X: sx, Y: sy}, Button: 0})
		// Move down by 10 DIPs, X unchanged -> LineStart.X must stay ~3 (not jump to 15!).
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: sx, Y: sy + 10, Window: ui.Point{X: sx, Y: sy + 10}, Button: 0})
		_, live := ed.liveSelectedAnnotation(0, a)
		t.Logf("Arrow near edge: origStart=%+v liveStart=%+v", a.LineStart, live.LineStart)
		if math.Abs(float64(live.LineStart.X-a.LineStart.X)) > 1.0 {
			t.Errorf("Arrow near left edge jumped horizontally on vertical drag: origX=%.1f liveX=%.1f", a.LineStart.X, live.LineStart.X)
		}
	})
}
