package pdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

func buildTestFormPDF() []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R 5 0 R] /DR << /Font << /Helv 6 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Annots [4 0 R 5 0 R] /Resources << /Font << /Helv 6 0 R >> >> >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Tx /T (name) /TU (Name) /Rect [40 400 240 430] /P 3 0 R /F 4 /V (Alice) /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"5 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Btn /T (ok) /TU (OK) /Rect [40 340 64 364] /P 3 0 R /F 4 /AS /Off /V /Off /AP << /N << /Yes 7 0 R /Off 8 0 R >> >> >>\nendobj\n",
		"6 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		"7 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 24 24] /Length 22 >>\nstream\n0 0 1 rg 2 2 20 20 re f\nendstream\nendobj\n",
		"8 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 24 24] /Length 22 >>\nstream\n0 0 0 RG 1 1 22 22 re S\nendstream\nendobj\n",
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

func TestEditContentInsertTextAndImageWithUndo(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)

	// Insert text and verify it appears in extracted metadata after single-page invalidation.
	if err := ed.InsertText(t.Context(), 1, TextInsertSpec{
		Position: PagePoint{X: 40, Y: 100},
		Text:     "Editable Content Line",
		FontSize: 16,
		Color:    RGBA{R: 15, G: 30, B: 90, A: 255},
	}); err != nil {
		t.Fatalf("InsertText: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 && v.metadata[0].data != nil })
	if !strings.Contains(v.metadata[0].data.Text, "Editable Content Line") {
		t.Fatalf("metadata text missing inserted text: %q", v.metadata[0].data.Text)
	}

	// Insert PNG-encoded image bytes (such as a signature).
	sig := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		for y := range 20 {
			sig.SetNRGBA(x, y, color.NRGBA{R: 10, G: 80, B: 200, A: 200})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, sig); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := ed.InsertImage(t.Context(), 1, ImageInsertSpec{
		Rect: PageRect{X: 40, Y: 180, W: 120, H: 60},
		Data: pngBuf.Bytes(),
	}); err != nil {
		t.Fatalf("InsertImage: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })

	// Undo both image and text -> extracted text no longer contains inserted line.
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo image: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo text: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 4 && v.metadata[0].data != nil })
	if strings.Contains(v.metadata[0].data.Text, "Editable Content Line") {
		t.Fatalf("undone text still present in page metadata: %q", v.metadata[0].data.Text)
	}
}

func TestEditAcroFormProgrammaticAndUndoSave(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil })

	// Read form fields.
	var fields []FormField
	var readErr error
	readDone := false
	if req := ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, readErr, readDone = f, err, true
	}); req == 0 {
		t.Fatal("ReadFormFields returned 0")
	}
	await(t, updates, view, func() bool { return readDone })
	if readErr != nil || len(fields) != 2 {
		t.Fatalf("ReadFormFields = %+v err=%v, want 2 fields", fields, readErr)
	}

	// Fill text field and check box programmatically.
	nextName := "Grace Hopper"
	if err := ed.SetFormField(t.Context(), 1, "name", FormValue{Text: &nextName}); err != nil {
		t.Fatalf("SetFormField text: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	checked := true
	if err := ed.SetFormField(t.Context(), 1, "ok", FormValue{Checked: &checked}); err != nil {
		t.Fatalf("SetFormField checkbox: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 2 })

	// Save, reopen, and confirm persisted form values.
	var saved bytes.Buffer
	saveDone := false
	var saveErr error
	ed.Save(t.Context(), &saved, SaveOptions{}, func(err error) {
		saveErr, saveDone = err, true
	})
	await(t, updates, view, func() bool { return saveDone })
	if saveErr != nil {
		t.Fatalf("Save form PDF: %v", saveErr)
	}

	// Undo checkbox -> verify Checked reverts to false.
	if err := ed.Undo(t.Context()); err != nil {
		t.Fatalf("Undo checkbox: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 3 })
	readDone = false
	ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, readErr, readDone = f, err, true
	})
	await(t, updates, view, func() bool { return readDone })
	for _, f := range fields {
		if f.Name == "ok" && f.Checked {
			t.Fatal("checkbox remained checked after Undo")
		}
	}

	// Verify saved copy retained both updates.
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 3 && v.cache[0].frame != nil })
	readDone = false
	ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, readErr, readDone = f, err, true
	})
	await(t, updates, view, func() bool { return readDone })
	if readErr != nil || len(fields) != 2 {
		t.Fatalf("reopened form fields = %+v err=%v", fields, readErr)
	}
	for _, f := range fields {
		if f.Name == "name" && f.Value != "Grace Hopper" {
			t.Fatalf("reopened name = %q, want Grace Hopper", f.Value)
		}
		if f.Name == "ok" && !f.Checked {
			t.Fatal("reopened checkbox was not checked")
		}
	}

	// Verify interactive click on checkbox toggles it via pointer input.
	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	// Checkbox is at PDF [40, 340, 64, 364] on 400x500 page -> displayed Y in [136, 160].
	cx, cy := v.pageToViewPoint(0, PagePoint{X: 52, Y: 148}, pageRect)
	prevRev := v.State().Edit.Revision
	view.ClickAt(ui.Point{X: cx, Y: cy})
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
}
