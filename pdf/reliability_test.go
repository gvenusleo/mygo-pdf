package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// uncomparableErr is a value-type error containing a slice so Go panics if
// compared directly via interface equality (==).
type uncomparableErr struct {
	tags []string
}

func (e uncomparableErr) Error() string { return "uncomparable host error" }

type uncomparableFailWriter struct{}

func (uncomparableFailWriter) Write([]byte) (int, error) {
	return 0, uncomparableErr{tags: []string{"disk"}}
}

func TestNotifyDoesNotPanicOnUncomparableError(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	var notified int
	v.OnChange(func(State) { notified++ })

	done := false
	ed.Save(t.Context(), uncomparableFailWriter{}, SaveOptions{}, func(err error) {
		done = true
	})
	await(t, updates, view, func() bool { return done && notified >= 1 })

	// Trigger another notify while both lastState.Edit.Err and State.Edit.Err hold
	// the same uncomparable error type; statesEqual must not panic.
	prevNotified := notified
	v.SetZoom(1.25)
	await(t, updates, view, func() bool { return notified > prevNotified })
	view.Frame()
}

func TestNilContextToleranceOnViewerMethods(t *testing.T) {
	v, view, updates := newTestView(t, 500, 400)
	var nilCtx context.Context
	id := v.LoadBytes(nilCtx, samplePDF(2), OpenDocument)
	if id == 0 {
		t.Fatal("LoadBytes(nil, ...) returned 0")
	}
	await(t, updates, view, func() bool { return v.document == id })

	if fid := v.Find(nilCtx, "Hello", FindForward); fid == 0 {
		t.Fatal("Find(nil, ...) returned 0")
	}
	await(t, updates, view, func() bool { return !v.findState.Searching })

	done := false
	if oid := v.ReadOutline(nilCtx, func(OutlineResult) { done = true }); oid == 0 {
		t.Fatal("ReadOutline(nil, ...) returned 0")
	}
	await(t, updates, view, func() bool { return done })
}

func TestReadMetadataAndReadOutlineCancelGuarantees(t *testing.T) {
	v, view, updates := newTestView(t, 500, 400)
	id := v.LoadBytes(t.Context(), readingToolPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == id })

	var metaErr error
	metaCalled := false
	var outlineRes OutlineResult
	outlineCalled := false

	mID := v.ReadMetadata(t.Context(), func(_ DocumentMetadata, err error) {
		metaErr, metaCalled = err, true
	})
	oID := v.ReadOutline(t.Context(), func(res OutlineResult) {
		outlineRes, outlineCalled = res, true
	})
	if mID == 0 || oID == 0 {
		t.Fatalf("expected non-zero IDs, got meta=%d outline=%d", mID, oID)
	}
	// Replace the document immediately; both callbacks must still fire with ErrDocumentClosed (or succeed cleanly).
	v.LoadBytes(t.Context(), samplePDF(1), OpenDocument)
	await(t, updates, view, func() bool { return metaCalled && outlineCalled })
	if metaErr != nil && !errors.Is(metaErr, ErrDocumentClosed) {
		t.Fatalf("ReadMetadata error = %v, want nil or ErrDocumentClosed", metaErr)
	}
	if outlineRes.Err != nil && !errors.Is(outlineRes.Err, ErrDocumentClosed) {
		t.Fatalf("ReadOutline error = %v, want nil or ErrDocumentClosed", outlineRes.Err)
	}
}

func TestDeleteAndNudgePendingAnnotationAndRapidNudge(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	id, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{
		Kind:  AnnotationRect,
		Rect:  PageRect{X: 40, Y: 40, W: 80, H: 50},
		Color: RGBA{R: 220, G: 20, B: 20, A: 255},
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && len(ed.annots[0]) == 1 })

	// 1. Duplicate and immediately DeleteSelected before the worker caches the duplicate.
	ed.SelectAnnotation(id)
	dupID, err := ed.DuplicateSelected(t.Context())
	if err != nil || dupID == "" {
		t.Fatalf("DuplicateSelected: id=%q err=%v", dupID, err)
	}
	if err := ed.DeleteSelected(t.Context()); err != nil {
		t.Fatalf("DeleteSelected immediately after DuplicateSelected failed: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if len(ed.annots[0]) != 1 || ed.annots[0][0].ID != id {
		t.Fatalf("expected duplicate to be deleted cleanly, got %+v", ed.annots[0])
	}

	// 2. Rapid consecutive nudges must accumulate rather than bouncing back when an earlier reply lands.
	ed.SelectAnnotation(id)
	if !ed.handleNudgeKey(ui.KeyEvent{Key: ui.KeyRight, Mods: ui.Shift}) {
		t.Fatal("nudge 1 failed")
	}
	if !ed.handleNudgeKey(ui.KeyEvent{Key: ui.KeyRight, Mods: ui.Shift}) {
		t.Fatal("nudge 2 failed")
	}
	// Let nudge 1 land on UI thread while nudge 2 is still in flight or queued.
	await(t, updates, view, func() bool { return v.State().Edit.Revision >= 4 })
	if !ed.handleNudgeKey(ui.KeyEvent{Key: ui.KeyRight, Mods: ui.Shift}) {
		t.Fatal("nudge 3 failed")
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 6 })
	gotX := ed.annots[0][0].Rect.X
	if gotX < 69.5 || gotX > 70.5 {
		t.Fatalf("rapid 3x Shift+Right nudge ended at X=%.2f, want 70.00 (40 + 30)", gotX)
	}
}

func TestFlushPendingFormHistoryPreservesDirtyOnCanceledCtx(t *testing.T) {
	loader := testEngine(t)
	eng, err := loader()
	if err != nil {
		t.Skip(err)
	}
	doc, err := eng.OpenBytes(t.Context(), 1, buildTestFormPDF(), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer eng.Close(doc)

	ed := newEditor(&Viewer{})
	ed.ensureWorkerHistory(doc.ID)
	ed.ensureFormPreSnapshot(t.Context(), eng, doc, 0)
	if err := eng.SetFormField(t.Context(), doc, 0, "name", pdfium.FormFieldValue{Text: new("Edited")}); err != nil {
		t.Fatalf("SetFormField: %v", err)
	}
	ed.formPreDirty = true

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	ed.flushPendingFormHistory(canceled, eng, doc)
	if !ed.formPreDirty || len(ed.formPreFields) == 0 {
		t.Fatalf("canceled flush dropped pending form dirty/snapshot state: dirty=%v fields=%d",
			ed.formPreDirty, len(ed.formPreFields))
	}
	// A subsequent flush with a live context commits cleanly to history.
	ed.flushPendingFormHistory(t.Context(), eng, doc)
	if ed.formPreDirty || !ed.workerHistory.dirty() || !ed.workerHistory.canUndo() {
		t.Fatalf("subsequent live flush failed: dirty=%v hist=%+v", ed.formPreDirty, ed.workerHistory.snapshot())
	}
}

func buildMultilineFormPDF() []byte {
	// Ff = 4096 (bit 13 = Multiline).
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R] /DR << /Font << /Helv 5 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Annots [4 0 R] /Resources << /Font << /Helv 5 0 R >> >> >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Tx /Ff 4096 /T (notes) /Rect [40 340 260 440] /P 3 0 R /F 4 /V (Line1) /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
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

func TestFormShiftSpaceBackspaceAndMultilineEnter(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildMultilineFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil && len(ed.formFields[0]) == 1 })

	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	// Click inside multiline text field "notes" (PDF [40,340,260,440] -> displayed Y in [60,160]).
	tx, ty := v.pageToViewPoint(0, PagePoint{X: 120, Y: 100}, pageRect)
	view.ClickAt(ui.Point{X: tx, Y: ty})
	await(t, updates, view, func() bool { return ed.formTextFocused })

	// 1. Shift+Space alone must mark Dirty & CanUndo and insert a space.
	prevRev := v.State().Edit.Revision
	view.Key(ui.Shift, ui.KeySpace)
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	if !v.State().Edit.Dirty || !v.State().Edit.CanUndo {
		t.Fatalf("Shift+Space did not set Dirty/CanUndo: %+v", v.State().Edit)
	}

	// 2. Enter in a multiline text field inserts a newline; Backspace deletes and is undoable.
	prevRev = v.State().Edit.Revision
	view.Key(0, ui.KeyEnter)
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	prevRev = v.State().Edit.Revision
	viewerCommandClient{v: v}.ReplaceText(nil, "Line2")
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	prevRev = v.State().Edit.Revision
	view.Key(0, ui.KeyBackspace)
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	ed.blurFormFocus()

	readNotes := func() string {
		var val string
		done := false
		ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
			if len(f) == 1 {
				val = f[0].Value
			}
			done = true
		})
		await(t, updates, view, func() bool { return done })
		return val
	}
	got := readNotes()
	if !strings.Contains(got, " ") || !strings.Contains(got, "Line") || (!strings.Contains(got, "\r") && !strings.Contains(got, "\n")) {
		t.Fatalf("unexpected multiline form value after Shift+Space/Enter/Backspace: %q", got)
	}
	// Undo must revert the whole form session back to "Line1".
	prevRev = v.State().Edit.Revision
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo form session: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	if afterUndo := readNotes(); afterUndo != "Line1" {
		t.Fatalf("after Undo got %q, want Line1", afterUndo)
	}
	// Redo must restore the edited multiline value cleanly.
	prevRev = v.State().Edit.Revision
	if err := ed.Redo(t.Context()); err != nil {
		t.Fatalf("Redo form session: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	if afterRedo := readNotes(); afterRedo != got {
		t.Fatalf("after Redo got %q, want %q", afterRedo, got)
	}
}

func TestSynchronousPermissionChecks(t *testing.T) {
	v, ed, _, _ := newEditableTestViewer(t, 1)

	// Deny all edit permissions on the active document.
	ed.resetForDocument(v.document, false, false, false, false)

	if _, err := ed.AddAnnotation(t.Context(), 1, AnnotationSpec{Kind: AnnotationNote}); !errors.Is(err, ErrPermission) {
		t.Fatalf("AddAnnotation without canAnnotate = %v, want sync ErrPermission", err)
	}
	if err := ed.RotatePages(t.Context(), []int{1}, 1); !errors.Is(err, ErrPermission) {
		t.Fatalf("RotatePages without canAssemble = %v, want sync ErrPermission", err)
	}
	if err := ed.CropPage(t.Context(), 1, PageRect{X: 10, Y: 10, W: 100, H: 100}); !errors.Is(err, ErrPermission) {
		t.Fatalf("CropPage without canModify = %v, want sync ErrPermission", err)
	}
	if err := ed.InsertText(t.Context(), 1, TextInsertSpec{Text: "hi"}); !errors.Is(err, ErrPermission) {
		t.Fatalf("InsertText without canModify = %v, want sync ErrPermission", err)
	}
	val := "x"
	if err := ed.SetFormField(t.Context(), 1, "notes", FormValue{Text: &val}); !errors.Is(err, ErrPermission) {
		t.Fatalf("SetFormField without canFillForms = %v, want sync ErrPermission", err)
	}
	var tinyPNG bytes.Buffer
	_ = png.Encode(&tinyPNG, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	if err := ed.SetPendingImage(ImageInsertSpec{Data: tinyPNG.Bytes()}); !errors.Is(err, ErrPermission) {
		t.Fatalf("SetPendingImage without canAnnotate = %v, want sync ErrPermission", err)
	}
	if _, err := ed.ImportPagesReaderAt(t.Context(), bytes.NewReader(samplePDF(1)), int64(len(samplePDF(1))), "", nil, 0); !errors.Is(err, ErrPermission) {
		t.Fatalf("ImportPagesReaderAt without canAssemble = %v, want sync ErrPermission", err)
	}
}

func TestCancelCropClearPendingImageAndImportPagesReaderAt(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 2)

	// 1. CancelCrop clears pending crop and switches back to ToolSelect.
	ed.SetTool(ToolCrop)
	if !v.State().Edit.HasPendingCrop || v.State().Edit.Tool != ToolCrop {
		t.Fatalf("expected active crop state, got %+v", v.State().Edit)
	}
	ed.CancelCrop()
	if v.State().Edit.HasPendingCrop || v.State().Edit.Tool != ToolSelect {
		t.Fatalf("CancelCrop left crop active: %+v", v.State().Edit)
	}

	// 2. SetPendingImage validates bounds, redraws on replacement, and ClearPendingImage clears cleanly.
	var tinyPNG bytes.Buffer
	_ = png.Encode(&tinyPNG, image.NewNRGBA(image.Rect(0, 0, 8, 8)))
	if err := ed.SetPendingImage(ImageInsertSpec{Data: tinyPNG.Bytes()}); err != nil {
		t.Fatalf("SetPendingImage: %v", err)
	}
	rev1 := ed.overlayRev
	if err := ed.SetPendingImage(ImageInsertSpec{Data: tinyPNG.Bytes()}); err != nil {
		t.Fatalf("SetPendingImage replace: %v", err)
	}
	if ed.overlayRev <= rev1 {
		t.Fatal("replacing pending image while already in ToolImage did not bump overlayRev")
	}
	ed.ClearPendingImage()
	if v.State().Edit.HasPendingImage || v.State().Edit.Tool != ToolSelect {
		t.Fatalf("ClearPendingImage left image staged: %+v", v.State().Edit)
	}
	if err := ed.SetPendingImage(ImageInsertSpec{Image: image.NewNRGBA(image.Rect(0, 0, maxImageDim+1, 1))}); !errors.Is(err, ErrLimit) {
		t.Fatalf("SetPendingImage oversized = %v, want ErrLimit", err)
	}

	// 3. ImportPagesReaderAt streams source pages, closes released, and supports Undo/Redo.
	srcPDF := samplePDF(2)
	released, err := ed.ImportPagesReaderAt(t.Context(), bytes.NewReader(srcPDF), int64(len(srcPDF)), "", []int{1}, 1)
	if err != nil {
		t.Fatalf("ImportPagesReaderAt: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().PageCount == 3 && v.State().Edit.CanUndo })
	waitReleased(t, released)
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo ImportPagesReaderAt: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().PageCount == 2 })
	if err := ed.Redo(t.Context()); err != nil {
		t.Fatalf("Redo ImportPagesReaderAt: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().PageCount == 3 })
}

func TestContiguousAndScatteredMovePagesUndo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 5)
	// Crop each page to a unique width so order can be verified directly.
	for i := range 5 {
		if err := ed.CropPage(t.Context(), i+1, PageRect{X: 0, Y: 0, W: float32(100 + i*20), H: 200}); err != nil {
			t.Fatalf("CropPage %d: %v", i+1, err)
		}
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 5 })
	wantWidths := func() [5]float32 {
		var out [5]float32
		for i := range 5 {
			out[i] = v.layout.Geometry.Size(i).Width
		}
		return out
	}
	initial := wantWidths()

	// Contiguous block move [3, 4] -> dest 1 (fast O(k) undo path).
	if err := ed.MovePages(t.Context(), []int{3, 4}, 1); err != nil {
		t.Fatalf("MovePages contiguous: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 6 })
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo contiguous MovePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 7 })
	if got := wantWidths(); got != initial {
		t.Fatalf("after contiguous MovePages Undo widths = %v, want %v", got, initial)
	}

	// Scattered non-contiguous move [5, 2] -> dest 2 (fallback invOrder undo path).
	if err := ed.MovePages(t.Context(), []int{5, 2}, 2); err != nil {
		t.Fatalf("MovePages scattered: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 8 })
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo scattered MovePages: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 9 })
	if got := wantWidths(); got != initial {
		t.Fatalf("after scattered MovePages Undo widths = %v, want %v", got, initial)
	}
}

func TestCharBandIndexMatchesLinearScan(t *testing.T) {
	// Synthesize a dense 200x100 character grid (20,000 glyph boxes).
	chars := make([]pdfium.Rect, 0, 20_000)
	for row := range 200 {
		y := float32(row) * 0.0048
		for col := range 100 {
			x := float32(col) * 0.0095
			chars = append(chars, pdfium.Rect{X: x, Y: y, W: 0.008, H: 0.004})
		}
	}
	data := &geometry{Chars: chars}
	bands := buildCharBands(chars)
	if bands == nil {
		t.Fatal("expected non-nil charBandIndex")
	}
	probes := [][2]float32{
		{0.001, 0.001}, {0.5, 0.5}, {0.99, 0.99}, {0.123, 0.456},
		{-0.05, 0.5}, {1.05, 0.5}, {0.5, -0.05}, {0.5, 1.05},
		{0.0085, 0.0045}, {0.333, 0.777},
	}
	for _, pt := range probes {
		x, y := pt[0], pt[1]
		if got, want := characterAtIndexed(data, bands, x, y, false), characterAt(data, x, y, false); got != want {
			t.Fatalf("exact hit (%g,%g) = %d, want %d", x, y, got, want)
		}
		if got, want := characterAtIndexed(data, bands, x, y, true), characterAt(data, x, y, true); got != want {
			t.Fatalf("nearest hit (%g,%g) = %d, want %d", x, y, got, want)
		}
		if got, want := characterNearIndexed(data, bands, x, y, 0.025), characterNear(data, x, y, 0.025); got != want {
			t.Fatalf("near hit (%g,%g) = %d, want %d", x, y, got, want)
		}
	}
}

func BenchmarkCharacterAtDensePage(b *testing.B) {
	chars := make([]pdfium.Rect, 0, 20_000)
	for row := range 200 {
		y := float32(row) * 0.0048
		for col := range 100 {
			x := float32(col) * 0.0095
			chars = append(chars, pdfium.Rect{X: x, Y: y, W: 0.008, H: 0.004})
		}
	}
	data := &geometry{Chars: chars}
	bands := buildCharBands(chars)
	b.Run("Linear", func(b *testing.B) {
		for b.Loop() {
			_ = characterAt(data, 0.99, 0.5, false)
		}
	})
	b.Run("Indexed", func(b *testing.B) {
		for b.Loop() {
			_ = characterAtIndexed(data, bands, 0.99, 0.5, false)
		}
	})
}
