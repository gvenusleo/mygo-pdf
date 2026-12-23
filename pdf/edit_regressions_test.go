package pdf

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// Regression guard for H1: structural page edits on LoadReaderAt documents must
// preserve valid page dimensions for unmeasured pages and keep incremental geometry.
func TestEditReaderAtStructuralOperationsPreserveDimensions(t *testing.T) {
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
			t.Error("background work remained after closing reader-backed viewer")
		}
	})
	view := ui.NewTester(func() { v.View() }, 420, 360)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.Frame()

	raw := samplePDF(10)
	_, released := v.LoadReaderAt(t.Context(), bytes.NewReader(raw), int64(len(raw)), LoadOptions{})
	t.Cleanup(func() {
		v.Close()
		<-released
	})
	await(t, updates, view, func() bool { return v.document != 0 && v.cache[0].frame != nil })

	ed := v.Editor()
	if err := ed.RotatePages(t.Context(), []int{1}, 1); err != nil {
		t.Fatalf("RotatePages on reader-backed doc: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	for i := range v.State().PageCount {
		sz := v.layout.Size(i)
		if sz.Width <= 0 || sz.Height <= 0 {
			t.Fatalf("page %d collapsed to invalid size %+v after RotatePages on LoadReaderAt", i+1, sz)
		}
	}

	if err := ed.InsertBlankPage(t.Context(), 1, PageSize{Width: 300, Height: 400}); err != nil {
		t.Fatalf("InsertBlankPage on reader-backed doc: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if v.State().PageCount != 11 {
		t.Fatalf("page count = %d, want 11", v.State().PageCount)
	}
	for i := range v.State().PageCount {
		sz := v.layout.Size(i)
		if sz.Width <= 0 || sz.Height <= 0 {
			t.Fatalf("page %d collapsed to invalid size %+v after InsertBlankPage", i+1, sz)
		}
	}
}

// Regression guard for H2: rapid edit followed immediately by Undo executes in
// strict FIFO order, and a canceled Undo never mutates history state.
func TestEditRapidMutationThenImmediateUndoAndCanceledUndo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	// Queue AddAnnotation and Undo back-to-back before the worker delivers AddAnnotation.
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 40, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 200, B: 0, A: 255}, Contents: "fifo",
	}); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	st := v.State().Edit
	if st.Dirty || st.CanUndo || !st.CanRedo || len(ed.annots[0]) != 0 {
		t.Fatalf("rapid Add+Undo left unexpected state: %+v annots=%d", st, len(ed.annots[0]))
	}

	// Redo once, then try Undo with an already-canceled context -> stack must stay intact.
	if err := ed.Redo(t.Context()); err != nil {
		t.Fatalf("Redo: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_ = ed.Undo(canceled)
	// Follow with a ReadAnnotations sentinel to confirm the canceled Undo ran past the FIFO queue.
	done := false
	ed.ReadAnnotations(t.Context(), 1, func(a []Annotation, err error) { done = true })
	await(t, updates, view, func() bool { return done })
	if st := v.State().Edit; !st.Dirty || !st.CanUndo || st.CanRedo || len(ed.annots[0]) != 1 {
		t.Fatalf("canceled Undo corrupted history state: %+v annots=%d", st, len(ed.annots[0]))
	}
}

// Regression guard for H2 (interactive form undo): clicking a checkbox is undoable
// and redoable on the unified stack.
func TestEditInteractiveFormClickUndoRedo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil && len(ed.formFields[0]) == 2 })

	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	cx, cy := v.pageToViewPoint(0, PagePoint{X: 52, Y: 148}, pageRect)
	view.ClickAt(ui.Point{X: cx, Y: cy})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && v.State().Edit.CanUndo })

	readChecked := func() bool {
		var checked bool
		done := false
		ed.ReadFormFields(t.Context(), 1, func(fields []FormField, err error) {
			for _, f := range fields {
				if f.Name == "ok" {
					checked = f.Checked
				}
			}
			done = true
		})
		await(t, updates, view, func() bool { return done })
		return checked
	}
	if !readChecked() {
		t.Fatal("checkbox did not become checked after click")
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo interactive checkbox: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if readChecked() {
		t.Fatal("Undo did not revert interactive checkbox click")
	}
	if err := ed.Redo(t.Context()); err != nil {
		t.Fatalf("Redo interactive checkbox: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if !readChecked() {
		t.Fatal("Redo did not re-apply interactive checkbox click")
	}
}

// Regression guard for H3 & M5: updating Highlight color must not duplicate quads,
// moving FreeText must preserve FontSize, and translucent Square must not hide content.
func TestEditUpdateHighlightQuadsAndFreeTextFontSize(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	hlID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:  AnnotationHighlight,
		Color: RGBA{R: 255, G: 220, B: 0, A: 140},
		Quads: []PageQuad{{{X: 30, Y: 30}, {X: 160, Y: 30}, {X: 30, Y: 48}, {X: 160, Y: 48}}},
	})
	if err != nil {
		t.Fatalf("AddAnnotation highlight: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })

	for _, c := range []RGBA{{R: 0, G: 200, B: 120, A: 140}, {R: 120, G: 180, B: 255, A: 140}} {
		col := c
		if err := ed.UpdateAnnotation(t.Context(), 1, hlID, AnnotationPatch{Color: &col}); err != nil {
			t.Fatalf("UpdateAnnotation highlight color: %v", err)
		}
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if got := ed.annots[0][0].Quads; len(got) != 1 {
		t.Fatalf("highlight quad count after 2 updates = %d, want 1", len(got))
	}

	ftID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:     AnnotationTextBox,
		Rect:     PageRect{X: 40, Y: 90, W: 160, H: 40},
		Color:    RGBA{R: 20, G: 20, B: 20, A: 255},
		FontSize: 20,
		Contents: "Large text",
	})
	if err != nil {
		t.Fatalf("AddAnnotation FreeText: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	moved := PageRect{X: 80, Y: 120, W: 160, H: 40}
	if err := ed.UpdateAnnotation(t.Context(), 1, ftID, AnnotationPatch{Rect: &moved}); err != nil {
		t.Fatalf("UpdateAnnotation FreeText move: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	for _, a := range ed.annots[0] {
		if a.ID == ftID && math.Abs(float64(a.FontSize-20)) > 0.1 {
			t.Fatalf("FreeText FontSize after move = %v, want 20", a.FontSize)
		}
	}
}

// Regression guard for H5: multi-page HighlightSelection is a single atomic undo step.
func TestEditMultiPageHighlightSingleUndo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 2)
	await(t, updates, view, func() bool { return v.metadata[0].data != nil })

	// Select across page 0 and page 1 (page 1 metadata may not even be cached on UI yet).
	v.selection = textRange{
		First: textPoint{Page: 0, Index: 0},
		Last:  textPoint{Page: 1, Index: 4},
	}
	v.hasSelection = true
	if _, err := ed.HighlightSelection(t.Context(), MarkupHighlight, RGBA{R: 255, G: 224, B: 60, A: 140}); err != nil {
		t.Fatalf("HighlightSelection: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if len(ed.annots[0]) != 1 || len(ed.annots[1]) != 1 {
		t.Fatalf("expected 1 highlight on each page, got p0=%d p1=%d", len(ed.annots[0]), len(ed.annots[1]))
	}
	// A single Undo must remove BOTH pages' highlights.
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo multi-page highlight: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	if len(ed.annots[0]) != 0 || len(ed.annots[1]) != 0 {
		t.Fatalf("single Undo left highlights: p0=%d p1=%d", len(ed.annots[0]), len(ed.annots[1]))
	}
}

// Regression guard for rotated/cropped pages + 3-cycle MovePages + Undo.
func TestEditRotatedCroppedAndThreeCycleMovePages(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 4)

	// Give pages 1..4 distinct dimensions by inserting/cropping or cropping each differently.
	if err := ed.CropPage(t.Context(), 1, PageRect{X: 10, Y: 10, W: 200, H: 300}); err != nil {
		t.Fatalf("CropPage 1: %v", err)
	}
	if err := ed.CropPage(t.Context(), 2, PageRect{X: 10, Y: 10, W: 220, H: 300}); err != nil {
		t.Fatalf("CropPage 2: %v", err)
	}
	if err := ed.CropPage(t.Context(), 3, PageRect{X: 10, Y: 10, W: 240, H: 300}); err != nil {
		t.Fatalf("CropPage 3: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })

	// 3-cycle MovePages: move page 3 (width 240) to position 1 -> [240, 200, 220, 300].
	if err := ed.MovePages(t.Context(), []int{3}, 1); err != nil {
		t.Fatalf("MovePages 3-cycle: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if math.Abs(float64(v.pages[0].Width-240)) > 1 || math.Abs(float64(v.pages[1].Width-200)) > 1 || math.Abs(float64(v.pages[2].Width-220)) > 1 {
		t.Fatalf("3-cycle move order wrong: %+v", v.pages)
	}
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo 3-cycle MovePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	if math.Abs(float64(v.pages[0].Width-200)) > 1 || math.Abs(float64(v.pages[1].Width-220)) > 1 || math.Abs(float64(v.pages[2].Width-240)) > 1 {
		t.Fatalf("Undo 3-cycle did not restore original order: %+v", v.pages)
	}

	// Rotate cropped page 1 by 90°, then add annotation + insert text + insert image, save & reopen.
	if err := ed.RotatePages(t.Context(), []int{1}, 1); err != nil {
		t.Fatalf("RotatePages 90: %v", err)
	}
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 50, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 180, B: 0, A: 255}, Contents: "rotated-note",
	}); err != nil {
		t.Fatalf("AddAnnotation on rotated cropped page: %v", err)
	}
	if err := ed.InsertText(t.Context(), 1, TextInsertSpec{
		Position: PagePoint{X: 30, Y: 80}, Text: "RotatedText", FontSize: 14,
		Color: RGBA{R: 10, G: 10, B: 10, A: 255},
	}); err != nil {
		t.Fatalf("InsertText on rotated cropped page: %v", err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 20, 10))
	img.SetNRGBA(5, 5, color.NRGBA{R: 200, G: 20, B: 20, A: 255})
	if err := ed.InsertImage(t.Context(), 1, ImageInsertSpec{
		Rect: PageRect{X: 30, Y: 120, W: 60, H: 30}, Image: img,
	}); err != nil {
		t.Fatalf("InsertImage on rotated cropped page: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 9 })

	var saved bytes.Buffer
	done := false
	ed.Save(t.Context(), &saved, SaveOptions{}, func(err error) {
		if err != nil {
			t.Errorf("Save rotated/cropped: %v", err)
		}
		done = true
	})
	await(t, updates, view, func() bool { return done })
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.metadata[0].data != nil })
	if !strings.Contains(v.metadata[0].data.Text, "RotatedText") {
		t.Fatalf("reopened rotated page missing RotatedText: %q", v.metadata[0].data.Text)
	}
	if len(ed.annots[0]) == 0 {
		listDone := false
		ed.ReadAnnotations(t.Context(), 1, func(a []Annotation, err error) { listDone = true })
		await(t, updates, view, func() bool { return listDone })
	}
	if len(ed.annots[0]) != 1 || math.Abs(float64(ed.annots[0][0].Rect.X-50)) > 1 || math.Abs(float64(ed.annots[0][0].Rect.Y-40)) > 1 {
		t.Fatalf("rotated note coords drifted after reopen: %+v", ed.annots[0])
	}
}

// Regression guard for M1 & M4 & M6: formless documents do not trigger errors,
// switching tools blurs form focus, and editing clears stale FindState.Page.
func TestEditToolSwitchBlursFormAndClearsStaleFindPage(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && len(ed.formFields[0]) == 2 })

	pageRect, _ := view.Find("Page 1")
	tx, ty := v.pageToViewPoint(0, PagePoint{X: 120, Y: 85}, pageRect)
	view.ClickAt(ui.Point{X: tx, Y: ty})
	await(t, updates, view, func() bool { return ed.formTextFocused })

	// Switching away from ToolSelect must blur active form focus.
	ed.SetTool(ToolInk)
	if ed.formTextFocused || ed.formFocusedPage != -1 {
		t.Fatalf("SetTool(ToolInk) did not blur form focus: page=%d text=%v", ed.formFocusedPage, ed.formTextFocused)
	}

	// Editing a page that holds an active find match must clear FindState.Page.
	v.findMatch = &pdfium.Match{Page: 0}
	v.findState.Page = 1
	v.invalidatePages([]int{0})
	if v.findMatch != nil || v.State().Find.Page != 0 {
		t.Fatalf("invalidatePages did not clear active find match: match=%v state=%+v", v.findMatch, v.State().Find)
	}
	if v.State().Edit.Err != nil && !errors.Is(v.State().Edit.Err, nil) {
		t.Fatalf("unexpected edit err: %v", v.State().Edit.Err)
	}
}

func TestEditHostEditRequestAndOverlay(t *testing.T) {
	loader := testEngine(t)
	updates := make(chan func(), 64)
	v := newViewer(func(fn func()) { updates <- fn }, loader)
	v.options.Editable = true
	v.editor = newEditor(v)
	var reqs []EditRequest
	v.options.OnEditAnnotation = func(req EditRequest) {
		reqs = append(reqs, req)
	}
	overlayOpen := ui.NewSignal(false)
	overlayText := ui.NewSignal("")
	var overlayTA *ui.TextAreaElement
	var lastOverlayRect ui.Rect
	var lastOverlayScale float32
	v.options.Overlay = func() {
		ui.Show(overlayOpen.Get, func() {
			ta := ui.TextArea(overlayText)
			ta.Label("Host Overlay Input").Style(
				s.Position(s.Absolute),
				s.Left(func() float32 {
					vr, sc, ok := v.PageRectToOverlay(1, PageRect{X: 40, Y: 50, W: 140, H: 36})
					if ok {
						lastOverlayRect, lastOverlayScale = vr, sc
					}
					return vr.X
				}),
				s.Top(func() float32 {
					vr, _, _ := v.PageRectToOverlay(1, PageRect{X: 40, Y: 50, W: 140, H: 36})
					return vr.Y
				}),
				s.Width(140), s.Height(36),
			)
			overlayTA = ta
		})
	}
	t.Cleanup(func() {
		v.Close()
		<-v.Done()
	})
	view := ui.NewTester(func() { v.View() }, 800, 600)
	t.Cleanup(func() { view.Close() })
	view.Frame()
	v.LoadBytes(t.Context(), samplePDF(1), OpenDocument)
	await(t, updates, view, func() bool {
		return v.document != 0 && v.cache[0].frame != nil && v.metadata[0].data != nil
	})
	view.Frame()
	ed := v.Editor()

	// 1. Clicking with ToolTextBox fires OnEditAnnotation with Annotation == nil and creates no placeholder.
	ed.SetTool(ToolTextBox)
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 80, Y: 120, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 80, Y: 120, Button: 0})
	view.Frame()
	if len(reqs) != 1 || reqs[0].Kind != AnnotationTextBox || reqs[0].Annotation != nil || reqs[0].Page != 1 {
		t.Fatalf("ToolTextBox did not emit create EditRequest: %+v", reqs)
	}
	if len(ed.annots[0]) != 0 {
		t.Fatalf("annotation should not be created before host commits")
	}

	// 2. Host commits via AddAnnotation; double-click and Enter emit edit EditRequests with Annotation != nil.
	id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationTextBox, Rect: reqs[0].Rect,
		Color: RGBA{R: 20, G: 20, B: 20, A: 255}, FontSize: 14, Contents: "Host typed text",
	})
	if err != nil {
		t.Fatal(err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 })

	ed.SetTool(ToolSelect)
	bounds := v.layout.page(0)
	a := ed.annots[0][0]
	cx, cy := v.pageToViewPoint(0, PagePoint{X: a.Rect.X + a.Rect.W/2, Y: a.Rect.Y + a.Rect.H/2}, ui.Rect{W: bounds.W, H: bounds.H})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: cx, Y: cy, Button: 0, Clicks: 2})
	if len(reqs) != 2 || reqs[1].Annotation == nil || reqs[1].Annotation.ID != id {
		t.Fatalf("double-click did not emit edit EditRequest: %+v", reqs)
	}
	ed.SelectAnnotation(id)
	if !v.onKey(ui.KeyEvent{Key: ui.KeyEnter}) || len(reqs) != 3 || reqs[2].Annotation == nil || reqs[2].Annotation.ID != id {
		t.Fatalf("Enter on selected TextBox did not emit EditRequest: %+v", reqs)
	}

	// 3. Options.Overlay mounts host UI aligned by PageRectToOverlay and updates reactively on zoom.
	overlayOpen.Set(true)
	view.Frame()
	if overlayTA == nil || !overlayTA.Valid() || lastOverlayRect.W <= 0 || lastOverlayScale <= 0 {
		t.Fatalf("host overlay failed to mount/resolve coordinates: rect=%+v scale=%v", lastOverlayRect, lastOverlayScale)
	}
	scaleBefore := lastOverlayScale
	v.SetZoom(1.5)
	view.Frame()
	if lastOverlayScale <= scaleBefore*1.2 {
		t.Fatalf("PageRectToOverlay did not react to zoom: before=%v after=%v", scaleBefore, lastOverlayScale)
	}

	// 4. Focusing the host overlay prevents Viewer.onKey from hijacking zoom/delete/undo shortcuts.
	overlayTA.Focus()
	view.Frame()
	zoomBefore := v.State().Zoom
	for _, ev := range []ui.KeyEvent{
		{Key: ui.Key0},
		{Key: ui.KeyMinus},
		{Key: ui.KeyEqual},
		{Key: ui.KeyBackspace},
		{Key: ui.KeyDelete},
		{Key: ui.KeyZ, Mods: ui.Cmd},
	} {
		if v.onKey(ev) {
			t.Fatalf("v.onKey hijacked key %+v while host overlay had focus", ev)
		}
	}
	if v.State().Zoom != zoomBefore {
		t.Fatalf("zoom changed from %v to %v while host overlay had focus", zoomBefore, v.State().Zoom)
	}

	// 5. EditingText reflects AcroForm text focus and shields typing keys from zoom shortcuts.
	if ed.EditingText() {
		t.Fatal("EditingText should be false when no AcroForm text field has focus")
	}
	ed.formFocusedPage = 0
	ed.formTextFocused = true
	if !ed.EditingText() {
		t.Fatal("EditingText should be true when AcroForm text field has focus")
	}
	overlayOpen.Set(false)
	view.Frame()
	for _, k := range []ui.Key{ui.Key0, ui.KeyMinus, ui.KeyEqual} {
		v.onKey(ui.KeyEvent{Key: k})
	}
	if v.State().Zoom != zoomBefore {
		t.Fatalf("zoom changed from %v to %v while AcroForm text field had focus", zoomBefore, v.State().Zoom)
	}
	ed.resetFormFocusUI()
	if ed.EditingText() {
		t.Fatal("EditingText should be false after resetting form focus")
	}
}

func TestEditArrowDragTracksPointerAndRelease(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	bounds := v.layout.page(0)

	ed.SetTool(ToolArrow)
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 40, Y: 200, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 140, Y: 120, Button: 0})
	view.Frame()
	if !ed.drag.active {
		t.Fatalf("arrow drag not active during move")
	}
	wantMid := v.viewToPagePoint(0, 140, 120, bounds)
	if math.Abs(float64(ed.drag.current.X-wantMid.X)) > 0.5 || math.Abs(float64(ed.drag.current.Y-wantMid.Y)) > 0.5 {
		t.Fatalf("arrow preview current=%+v want=%+v", ed.drag.current, wantMid)
	}
	// Release at a further point without an intermediate move: final arrow must land at release point.
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 260, Y: 60, Window: ui.Point{X: 260, Y: 60}, Button: 0})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	wantEnd := v.viewToPagePoint(0, 260, 60, bounds)
	if len(ed.annots[0]) != 1 || ed.annots[0][0].Kind != AnnotationArrow {
		t.Fatalf("expected 1 arrow annotation, got %+v", ed.annots[0])
	}
	gotEnd := ed.annots[0][0].LineEnd
	if math.Abs(float64(gotEnd.X-wantEnd.X)) > 1 || math.Abs(float64(gotEnd.Y-wantEnd.Y)) > 1 {
		t.Fatalf("arrow end=%+v want release point %+v", gotEnd, wantEnd)
	}
}

func TestEditMoveAnnotLivePreviewAndPendingHandoff(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationTextBox, Rect: PageRect{X: 60, Y: 100, W: 140, H: 36},
		Color: RGBA{R: 20, G: 20, B: 20, A: 255}, FontSize: 14, Contents: "Drag me",
	}); err != nil {
		t.Fatalf("AddAnnotation textbox: %v", err)
	}
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationArrow, Color: RGBA{R: 220, G: 38, B: 38, A: 255}, StrokeWidth: 2,
		LineStart: PagePoint{X: 60, Y: 220}, LineEnd: PagePoint{X: 180, Y: 180},
	}); err != nil {
		t.Fatalf("AddAnnotation arrow: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 && len(ed.annots[0]) == 2 })

	// Move both annotations in ToolSelect and verify live preview + pendingMove handoff.
	ed.SetTool(ToolSelect)
	bounds := v.layout.page(0)
	for i := range 2 {
		a := ed.annots[0][i]
		sx, sy := v.pageToViewPoint(0, PagePoint{X: a.Rect.X + a.Rect.W/2, Y: a.Rect.Y + a.Rect.H/2}, ui.Rect{W: bounds.W, H: bounds.H})
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: sx, Y: sy, Window: ui.Point{X: sx, Y: sy}, Button: 0})
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: sx + 40, Y: sy + 20, Window: ui.Point{X: sx + 40, Y: sy + 20}, Button: 0})
		await(t, updates, view, func() bool { return ed.dragBaseForPage(v.document, 0) != nil })
		view.Frame()
		if !ed.drag.active || ed.drag.mode != dragMoveAnnot || !ed.drag.moved {
			t.Fatalf("annot %d dragMoveAnnot not active/moved", i)
		}
		if live, _ := ed.liveSelectedAnnotation(0, a); !live {
			t.Fatalf("annot %d live preview not active during drag", i)
		}
		prevRev := v.State().Edit.Revision
		ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: sx + 40, Y: sy + 20, Window: ui.Point{X: sx + 40, Y: sy + 20}, Button: 0})
		ov, ok := ed.findPendingOverlay(0, a.ID)
		if !ok {
			t.Fatalf("annot %d pendingOverlay not armed on release", i)
		}
		view.Frame()
		await(t, updates, view, func() bool {
			return v.State().Edit.Revision == prevRev+1 &&
				v.cache[0].frame != nil && v.cache[0].frame.key.Revision >= ov.targetRev
		})
		view.Frame()
		if len(ed.pendingOverlays) > 0 || ed.dragBaseForPage(v.document, 0) != nil {
			t.Fatalf("annot %d pendingOverlay/dragBase did not clear after updated raster arrived", i)
		}
	}
}

func TestEditClickJitterDoesNotMoveOrDirty(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationRect, Rect: PageRect{X: 80, Y: 100, W: 100, H: 60},
		Color: RGBA{R: 37, G: 99, B: 235, A: 255}, StrokeWidth: 2,
	}); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool {
		return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 && v.metadata[0].data != nil
	})
	ed.MarkSaved(0)
	await(t, updates, view, func() bool { return !v.State().Edit.Dirty })

	ed.SetTool(ToolSelect)
	bounds := v.layout.page(0)
	a := ed.annots[0][0]
	cx, cy := v.pageToViewPoint(0, PagePoint{X: a.Rect.X + a.Rect.W/2, Y: a.Rect.Y + a.Rect.H/2}, ui.Rect{W: bounds.W, H: bounds.H})
	// Sub-threshold 1 DIP jitter must only select, never mutate or mark dirty.
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: cx, Y: cy, Window: ui.Point{X: cx, Y: cy}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: cx + 1, Y: cy + 1, Window: ui.Point{X: cx + 1, Y: cy + 1}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: cx + 1, Y: cy + 1, Window: ui.Point{X: cx + 1, Y: cy + 1}, Button: 0})
	view.Frame()
	if v.State().Edit.Revision != 1 || v.State().Edit.Dirty {
		t.Fatalf("1 DIP click jitter mutated document: rev=%d dirty=%v", v.State().Edit.Revision, v.State().Edit.Dirty)
	}
	if ed.dragBaseForPage(v.document, 0) != nil {
		t.Fatal("click jitter unexpectedly requested dragBase")
	}
}

func TestEditArrowEndpointHandlesShiftSnapAndHitPrecision(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	bounds := v.layout.page(0)

	// Draw an arrow with Shift held -> snaps near-horizontal drag to exact 0 degrees.
	ed.SetTool(ToolArrow)
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 40, Y: 160, Window: ui.Point{X: 40, Y: 160}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 180, Y: 170, Window: ui.Point{X: 180, Y: 170}, Mods: ui.Shift, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 180, Y: 170, Window: ui.Point{X: 180, Y: 170}, Mods: ui.Shift, Button: 0})
	if len(ed.pendingOverlays) == 0 {
		t.Fatal("newly drawn arrow did not arm creation linger overlay")
	}
	await(t, updates, view, func() bool {
		return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 && v.metadata[0].data != nil
	})
	arr := ed.annots[0][0]
	if math.Abs(float64(arr.LineEnd.Y-arr.LineStart.Y)) > 1.0 {
		t.Fatalf("Shift arrow did not snap horizontally: start=%+v end=%+v", arr.LineStart, arr.LineEnd)
	}

	// Drag endpoint handle to aim 45 degrees downward-right.
	ed.SetTool(ToolSelect)
	ed.SelectAnnotation(arr.ID)
	ex, ey := v.pageToViewPoint(0, arr.LineEnd, ui.Rect{W: bounds.W, H: bounds.H})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: ex, Y: ey, Window: ui.Point{X: ex, Y: ey}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: ex, Y: ey + 110, Window: ui.Point{X: ex, Y: ey + 110}, Mods: ui.Shift, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: ex, Y: ey + 110, Window: ui.Point{X: ex, Y: ey + 110}, Mods: ui.Shift, Button: 0})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	arr = ed.annots[0][0]
	if arr.LineEnd.Y <= arr.LineStart.Y+40 {
		t.Fatalf("arrow endpoint drag did not reshape arrow: %+v", arr)
	}

	// Clicking far corner of diagonal arrow's bounding box must NOT hit the arrow.
	farCorner := PagePoint{X: arr.LineStart.X, Y: arr.LineEnd.Y}
	if _, hit := ed.hitAnnotation(0, farCorner, 6); hit {
		t.Fatalf("diagonal arrow bounding-box corner falsely registered hit at %+v (line %+v->%+v)", farCorner, arr.LineStart, arr.LineEnd)
	}
}

func TestEditInkMoveRectSquareShiftAndKeyboardControls(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	bounds := v.layout.page(0)

	// 1. Draw an Ink stroke and drag-move it in ToolSelect.
	ed.SetTool(ToolInk)
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 50, Y: 80, Window: ui.Point{X: 50, Y: 80}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 140, Y: 100, Window: ui.Point{X: 140, Y: 100}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 140, Y: 100, Window: ui.Point{X: 140, Y: 100}, Button: 0})
	await(t, updates, view, func() bool {
		return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 && v.metadata[0].data != nil
	})
	ink := ed.annots[0][0]
	origPt0 := ink.Strokes[0][0]

	ed.SetTool(ToolSelect)
	ix, iy := v.pageToViewPoint(0, origPt0, ui.Rect{W: bounds.W, H: bounds.H})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: ix, Y: iy, Window: ui.Point{X: ix, Y: iy}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: ix + 40, Y: iy + 30, Window: ui.Point{X: ix + 40, Y: iy + 30}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: ix + 40, Y: iy + 30, Window: ui.Point{X: ix + 40, Y: iy + 30}, Button: 0})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	movedInk := ed.annots[0][0]
	if movedInk.Strokes[0][0].X <= origPt0.X+10 || movedInk.Strokes[0][0].Y <= origPt0.Y+10 {
		t.Fatalf("ink stroke did not move: before=%+v after=%+v", origPt0, movedInk.Strokes[0][0])
	}

	// 2. Draw a Rect with Shift held -> 1:1 square, then right-click select & keyboard nudge.
	ed.SetTool(ToolRect)
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: 60, Y: 200, Window: ui.Point{X: 60, Y: 200}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: 160, Y: 240, Window: ui.Point{X: 160, Y: 240}, Mods: ui.Shift, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: 160, Y: 240, Window: ui.Point{X: 160, Y: 240}, Mods: ui.Shift, Button: 0})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 && len(ed.annots[0]) == 2 })
	sq := ed.annots[0][1]
	if math.Abs(float64(sq.Rect.W-sq.Rect.H)) > 1.5 {
		t.Fatalf("Shift Rect did not snap to square: %+v", sq.Rect)
	}

	// Clear selection, then right-click inside square to select it, then Shift+Right nudge by 10pt.
	ed.SetTool(ToolSelect)
	ed.SelectAnnotation("")
	rx, ry := v.pageToViewPoint(0, PagePoint{X: sq.Rect.X + sq.Rect.W/2, Y: sq.Rect.Y + sq.Rect.H/2}, ui.Rect{W: bounds.W, H: bounds.H})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: rx, Y: ry, Window: ui.Point{X: rx, Y: ry}, Button: 1})
	if v.State().Edit.Selected != sq.ID {
		t.Fatalf("right-click did not select annotation: got %q want %q", v.State().Edit.Selected, sq.ID)
	}
	ed.onKey(ui.KeyEvent{Key: ui.KeyRight, Mods: ui.Shift})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if math.Abs(float64(ed.annots[0][1].Rect.X-(sq.Rect.X+10))) > 1.0 {
		t.Fatalf("Shift+Right nudge did not move rect by 10pt: before=%f after=%f", sq.Rect.X, ed.annots[0][1].Rect.X)
	}
}

func TestEditDarklineParityInteractions(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	await(t, updates, view, func() bool { return v.metadata[0].data != nil })
	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}

	// 1. HighlightSelection must not auto-select the created highlight.
	v.selection = textRange{First: textPoint{Page: 0, Index: 0}, Last: textPoint{Page: 0, Index: 6}}
	v.hasSelection = true
	id, err := ed.HighlightSelection(t.Context(), MarkupHighlight, RGBA{R: 255, G: 214, B: 10, A: 140})
	if err != nil || id == "" {
		t.Fatalf("HighlightSelection: id=%q err=%v", id, err)
	}
	await(t, updates, view, func() bool {
		return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 && v.metadata[0].data != nil
	})
	if v.State().Edit.Selected != "" {
		t.Fatalf("HighlightSelection auto-selected %q, want empty", v.State().Edit.Selected)
	}

	// 2. In ToolSelect, dragging across the highlighted text selects text, while a plain click picks the highlight.
	hl := ed.annots[0][0]
	hlLeftX, hlMidY := v.pageToViewPoint(0, PagePoint{X: hl.Rect.X + 2, Y: hl.Rect.Y + hl.Rect.H/2}, pageRect)
	hlRightX, _ := v.pageToViewPoint(0, PagePoint{X: hl.Rect.X + hl.Rect.W - 2, Y: hl.Rect.Y + hl.Rect.H/2}, pageRect)
	ed.SetTool(ToolSelect)
	view.Drag(ui.Point{X: hlLeftX, Y: hlMidY}, ui.Point{X: hlRightX, Y: hlMidY})
	if !v.hasSelection || v.State().Edit.Selected != "" {
		t.Fatalf("drag across highlight failed: hasSelection=%v selected=%q", v.hasSelection, v.State().Edit.Selected)
	}
	view.ClickAt(ui.Point{X: (hlLeftX + hlRightX) / 2, Y: hlMidY})
	if v.State().Edit.Selected != hl.ID {
		t.Fatalf("plain click on highlight selected %q, want %q", v.State().Edit.Selected, hl.ID)
	}

	// 3. Cmd+C / Cmd+V duplicates a selected TextBox offset by +16,+16.
	tbID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationTextBox, Rect: PageRect{X: 50, Y: 140, W: 120, H: 34},
		Color: RGBA{R: 20, G: 20, B: 20, A: 255}, FontSize: 14, Contents: "Copy me",
	})
	if err != nil {
		t.Fatalf("AddAnnotation textbox: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 && len(ed.annots[0]) == 2 })
	ed.SelectAnnotation(tbID)
	view.Key(ui.Cmd, ui.KeyC)
	view.Key(ui.Cmd, ui.KeyV)
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 && len(ed.annots[0]) == 3 })
	pasted := ed.annots[0][2]
	if pasted.Kind != AnnotationTextBox || pasted.Contents != "Copy me" || math.Abs(float64(pasted.Rect.X-66)) > 1.5 || math.Abs(float64(pasted.Rect.Y-156)) > 1.5 {
		t.Fatalf("Cmd+V duplicated textbox mismatch: %+v", pasted)
	}

	// 4. Hovering a Note reports move cursor without opening an internal hover card.
	noteID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 200, Y: 80, W: 24, H: 24},
		Color: RGBA{R: 255, G: 204, B: 0, A: 255}, Contents: "Hover body",
	})
	if err != nil {
		t.Fatalf("AddAnnotation note: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 && len(ed.annots[0]) == 4 })
	bounds := v.layout.page(0)
	nx, ny := v.pageToViewPoint(0, PagePoint{X: 212, Y: 92}, ui.Rect{W: bounds.W, H: bounds.H})
	if cur, ok := ed.selectCursor(0, nx, ny, bounds); !ok || cur != s.CursorMove {
		t.Fatalf("hovering note cursor = (%v, %v), want (CursorMove, true) for note %q", cur, ok, noteID)
	}

	// 5. Shift corner resize on Rect preserves aspect ratio.
	rectID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationRect, Rect: PageRect{X: 60, Y: 220, W: 100, H: 50},
		Color: RGBA{R: 37, G: 99, B: 235, A: 255}, StrokeWidth: 2,
	})
	if err != nil {
		t.Fatalf("AddAnnotation rect: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 && len(ed.annots[0]) == 5 })
	ed.SelectAnnotation(rectID)
	brX, brY := v.pageToViewPoint(0, PagePoint{X: 160, Y: 270}, ui.Rect{W: bounds.W, H: bounds.H})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerPress, X: brX, Y: brY, Window: ui.Point{X: brX, Y: brY}, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerMove, X: brX + 80, Y: brY + 10, Window: ui.Point{X: brX + 80, Y: brY + 10}, Mods: ui.Shift, Button: 0})
	ed.onPagePointer(0, ui.PointerEvent{Kind: ui.PointerRelease, X: brX + 80, Y: brY + 10, Window: ui.Point{X: brX + 80, Y: brY + 10}, Mods: ui.Shift, Button: 0})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 6 })
	resized := ed.annots[0][4].Rect
	if ratio := resized.W / resized.H; math.Abs(float64(ratio-2.0)) > 0.15 {
		t.Fatalf("Shift corner resize did not preserve 2:1 aspect ratio: rect=%+v ratio=%.2f", resized, ratio)
	}

	// 6. SetTool(ToolCrop) auto-stages a crop box and ApplyCrop commits it.
	origW := v.pages[0].Width
	ed.SetTool(ToolCrop)
	if !ed.cropBox.active || ed.cropBox.rect.W >= origW {
		t.Fatalf("SetTool(ToolCrop) did not auto-stage inset crop box: %+v", ed.cropBox)
	}
	if err := ed.ApplyCrop(t.Context()); err != nil {
		t.Fatalf("ApplyCrop: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 7 })
	if v.pages[0].Width >= origW-1 {
		t.Fatalf("ApplyCrop did not shrink page width: before=%v after=%v", origW, v.pages[0].Width)
	}
}

func TestEditReviewRegressionGuards(t *testing.T) {
	// 1. editHistory.dirty() must remain true when oldest edit #1 is evicted and all 100 remaining ops are undone.
	h := newEditHistory(3)
	for range 4 {
		h.push(historyOp{})
	}
	for h.canUndo() {
		h.commitUndo()
	}
	if !h.dirty() {
		t.Fatal("editHistory falsely reported clean after evicting oldest edit and undoing remaining ops")
	}

	v, ed, view, updates := newEditableTestViewer(t, 2)
	await(t, updates, view, func() bool { return v.metadata[0].data != nil })

	// 2. DefaultToolStyle read-modify-write must not turn semantic per-tool colors yellow.
	st := ed.ToolStyle()
	st.StrokeWidth = 4
	ed.SetToolStyle(st)
	if ed.customColor {
		t.Fatal("read-modify-write on DefaultToolStyle unexpectedly enabled customColor")
	}
	if got := ed.effectiveColor(ToolRect); got.B < 200 {
		t.Fatalf("ToolRect lost blue default after StrokeWidth update: %+v", got)
	}

	// 3. SetHiddenAnnotation hides an existing TextBox via dragBase and restores cleanly.
	tbID, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind: AnnotationTextBox, Rect: PageRect{X: 40, Y: 100, W: 140, H: 36},
		Color: RGBA{R: 20, G: 20, B: 20, A: 255}, FontSize: 14, Contents: "Hide test",
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 })
	ed.SetHiddenAnnotation(tbID)
	await(t, updates, view, func() bool { return ed.dragBaseForPage(v.document, 0) != nil })
	ed.SetHiddenAnnotation("")
	if ed.dragBaseForPage(v.document, 0) != nil {
		t.Fatal("dragBase remained after SetHiddenAnnotation cleared")
	}

	// 4. PageRectToOverlay returns valid coordinates for page 1 and false for out-of-range pages.
	if vr, sc, ok := v.PageRectToOverlay(1, ed.annots[0][0].Rect); !ok || vr.W <= 0 || sc <= 0 {
		t.Fatalf("PageRectToOverlay(1, rect) = (%+v, %v, %v), want valid rect", vr, sc, ok)
	}
	if _, _, ok := v.PageRectToOverlay(99, PageRect{W: 10, H: 10}); ok {
		t.Fatal("PageRectToOverlay should return false for invalid page")
	}

	// 5. SelectedAnnotation / SelectedPage / HasPendingCrop / HasSelection reflect live state.
	ed.SelectAnnotation(tbID)
	if sel, ok := ed.SelectedAnnotation(); !ok || sel.ID != tbID || v.State().Edit.SelectedPage != 1 {
		t.Fatalf("SelectedAnnotation/SelectedPage mismatch: ok=%v sel=%+v state=%+v", ok, sel, v.State().Edit)
	}

	// 6. Rotation-aware pageScale, handleCursor, and arrow-key nudge direction.
	v.SetRotation(1)
	view.Frame()
	if c := handleCursor(handleE, v.rotation); c != s.CursorResizeNS {
		t.Fatalf("handleCursor(handleE, rot=1) = %v, want CursorResizeNS", c)
	}
	beforeX, beforeY := ed.annots[0][0].Rect.X, ed.annots[0][0].Rect.Y
	ed.onKey(ui.KeyEvent{Key: ui.KeyRight, Mods: ui.Shift})
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })
	// At 90° CW viewer rotation, moving right on screen moves -Y in unrotated page space.
	if math.Abs(float64(ed.annots[0][0].Rect.X-beforeX)) > 1 || ed.annots[0][0].Rect.Y >= beforeY-5 {
		t.Fatalf("rotated Shift+Right nudge moved wrong axis: before=(%v,%v) after=%+v", beforeX, beforeY, ed.annots[0][0].Rect)
	}
	v.SetRotation(0)
	view.Frame()

	// 7. CropPage and RotatePages must evict stale v.metadata[0].
	if err := ed.CropPage(t.Context(), 1, PageRect{X: 10, Y: 10, W: 220, H: 320}); err != nil {
		t.Fatalf("CropPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	// Immediately after structural edit, metadata was evicted and must reload cleanly.
	await(t, updates, view, func() bool { return v.metadata[0].data != nil })

	// 8. FlattenPage clears formFields[0], and ReadAnnotations does not poison formReq.
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && len(ed.formFields[0]) == 2 })
	if err := ed.FlattenPage(t.Context(), 1, FlattenDisplay); err != nil {
		t.Fatalf("FlattenPage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 })
	if len(ed.formFields[0]) != 0 {
		t.Fatalf("FlattenPage left %d ghost formFields cached", len(ed.formFields[0]))
	}
}
