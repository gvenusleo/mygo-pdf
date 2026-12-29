package pdfium

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"strings"
	"testing"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// buildTwoPageFormPDF creates a 2-page PDF with a text field on page 1 and plain content on page 2.
func buildTwoPageFormPDF() []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [5 0 R] /DR << /Font << /Helv 6 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Annots [5 0 R] /Resources << /Font << /Helv 6 0 R >> >> >>\nendobj\n",
		"4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Resources << /Font << /Helv 6 0 R >> >> >>\nendobj\n",
		"5 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Tx /T (name) /Rect [50 400 250 430] /P 3 0 R /F 4 /V (Init) /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"6 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}
	return assemblePDFObjects(objects)
}

func assemblePDFObjects(objects []string) []byte {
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

func TestMultiPageFormFocusSurvivesOtherPageRender(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, buildTwoPageFormPDF(), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	// Click inside text field "name" on page 0 (PDF [50,400,250,430] -> displayed Y in [70,100]).
	pt := PagePoint{X: 120, Y: 85}
	res, err := e.FormPointerEvent(ctx, doc, 0, 1, pt, 0)
	if err != nil {
		t.Fatalf("FormPointerEvent down: %v", err)
	}
	res, err = e.FormPointerEvent(ctx, doc, 0, 2, pt, 0)
	if err != nil {
		t.Fatalf("FormPointerEvent up: %v", err)
	}
	if !res.TextFocused {
		t.Fatal("expected text field on page 0 to be focused")
	}

	// Render page 1 and list annotations on page 1 — simulating continuous scroll / prefetch.
	if _, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 1, Size: image.Pt(200, 250)}, false); err != nil {
		t.Fatalf("Render page 1: %v", err)
	}
	if _, err := e.ListAnnotations(ctx, doc, 1); err != nil {
		t.Fatalf("ListAnnotations page 1: %v", err)
	}

	// Typing via IME / ReplaceText into page 0 must still work without losing focus.
	rep, err := e.FormReplaceText(ctx, doc, 0, "XYZ")
	if err != nil {
		t.Fatalf("FormReplaceText: %v", err)
	}
	if !rep.Handled || !rep.Changed || !rep.TextFocused {
		t.Fatalf("form text input lost focus after rendering page 1: %+v", rep)
	}
	_ = e.FormKillFocus(ctx, doc)
	fields, err := e.ListFormFields(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListFormFields: %v", err)
	}
	if len(fields) != 1 || !strings.Contains(fields[0].Value, "XYZ") {
		t.Fatalf("page 0 text field lost typed input after page 1 render: %+v", fields)
	}
}

type failingReaderAt struct {
	data []byte
	fail bool
	err  error
}

func (r *failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if r.fail {
		return 0, r.err
	}
	return bytes.NewReader(r.data).ReadAt(p, off)
}

func buildMultiPagePDF(pages int) []byte {
	objects := make([]string, 0, pages+3)
	var kids strings.Builder
	for i := range pages {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", i+4)
	}
	objects = append(objects,
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		fmt.Sprintf("2 0 obj\n<< /Type /Pages /Kids [%s] /Count %d >>\nendobj\n", kids.String(), pages),
		"3 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	)
	for i := range pages {
		objects = append(objects, fmt.Sprintf(
			"%d 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] /Resources << /Font << /F1 3 0 R >> >> >>\nendobj\n",
			i+4,
		))
	}
	return assemblePDFObjects(objects)
}

func TestSavePropagatesUnderlyingReaderError(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	raw := buildMultiPagePDF(12)
	diskErr := errors.New("simulated disk failure")
	reader := &failingReaderAt{data: raw, err: diskErr}
	doc, err := e.OpenReader(ctx, 1, reader, int64(len(raw)), "", func() {})
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer e.Close(doc)

	reader.fail = true
	var out bytes.Buffer
	err = e.Save(ctx, doc, &out, SaveOptions{})
	if !errors.Is(err, diskErr) {
		t.Fatalf("Save masked reader error: got %v, want errors.Is(_, %v)", err, diskErr)
	}
}

func TestImportPagesReaderZeroCopy(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	dst, err := e.OpenBytes(ctx, 1, buildMultiPagePDF(2), "")
	if err != nil {
		t.Fatalf("OpenBytes dst: %v", err)
	}
	defer e.Close(dst)

	srcBytes := buildMultiPagePDF(3)
	added, sizes, err := e.ImportPagesReader(ctx, dst, bytes.NewReader(srcBytes), int64(len(srcBytes)), "", []int{0, 2}, 1)
	if err != nil {
		t.Fatalf("ImportPagesReader: %v", err)
	}
	if added != 2 || len(sizes) != 4 {
		t.Fatalf("ImportPagesReader added=%d len=%d, want 2 and 4", added, len(sizes))
	}
}

func TestUnnamedAnnotationsBatchDeleteStableIDs(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	// Two pre-existing annotations without /NM on page 0.
	pdf := assemblePDFObjects([]string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] /Annots [4 0 R 5 0 R] >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Text /Rect [20 350 40 370] /Contents (first) >>\nendobj\n",
		"5 0 obj\n<< /Type /Annot /Subtype /Text /Rect [80 350 100 370] /Contents (second) >>\nendobj\n",
	})
	doc, err := e.OpenBytes(ctx, 1, pdf, "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	list, err := e.ListAnnotations(ctx, doc, 0)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAnnotations = %d, err=%v", len(list), err)
	}
	// Delete both using IDs returned from a single snapshot.
	if err := e.DeleteAnnotation(ctx, doc, 0, list[0].ID); err != nil {
		t.Fatalf("DeleteAnnotation first: %v", err)
	}
	if err := e.DeleteAnnotation(ctx, doc, 0, list[1].ID); err != nil {
		t.Fatalf("DeleteAnnotation second (ID shifted!): %v", err)
	}
	after, err := e.ListAnnotations(ctx, doc, 0)
	if err != nil || len(after) != 0 {
		t.Fatalf("expected 0 annotations after deleting both, got %d (err=%v)", len(after), err)
	}
}

func TestFreeTextClearFontFamilyAndNativeSquareTranslucentAP(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()

	// 1. Clearing FontFamily on FreeText must clear mygo_font.
	doc, err := e.OpenBytes(ctx, 1, buildBlankPDF(300, 300), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID:         "ft-font",
		Subtype:    AnnotFreeText,
		Rect:       PageRect{X: 20, Y: 20, W: 140, H: 40},
		Color:      RGBA{R: 0, G: 0, B: 0, A: 255},
		FontSize:   14,
		FontFamily: "CustomSans",
		Contents:   "hello",
	}, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	if err := e.UpdateAnnotation(ctx, doc, 0, Annotation{
		ID:         "ft-font",
		Subtype:    AnnotFreeText,
		Rect:       PageRect{X: 20, Y: 20, W: 140, H: 40},
		Color:      RGBA{R: 0, G: 0, B: 0, A: 255},
		FontSize:   14,
		FontFamily: "",
		Contents:   "hello",
	}, nil); err != nil {
		t.Fatalf("UpdateAnnotation: %v", err)
	}
	list, err := e.ListAnnotations(ctx, doc, 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListAnnotations: %d, err=%v", len(list), err)
	}
	if list[0].FontFamily != "" {
		t.Fatalf("FontFamily = %q after clearing, want empty", list[0].FontFamily)
	}

	// 2. Updating a pre-existing native Square with translucent color must not emit undefined /GS gs.
	sqPDF := assemblePDFObjects([]string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 300] /Annots [4 0 R] >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Square /NM (sq1) /Rect [40 160 160 240] /C [1 0 0] >>\nendobj\n",
	})
	doc2, err := e.OpenBytes(ctx, 2, sqPDF, "")
	if err != nil {
		t.Fatalf("OpenBytes sqPDF: %v", err)
	}
	defer e.Close(doc2)
	if err := e.UpdateAnnotation(ctx, doc2, 0, Annotation{
		ID:          "sq1",
		Subtype:     AnnotSquare,
		Rect:        PageRect{X: 40, Y: 60, W: 120, H: 80},
		Color:       RGBA{R: 220, G: 20, B: 20, A: 128},
		StrokeWidth: 2,
	}, nil); err != nil {
		t.Fatalf("UpdateAnnotation native Square: %v", err)
	}
	var saved bytes.Buffer
	if err := e.Save(ctx, doc2, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save sqPDF: %v", err)
	}
	if bytes.Contains(saved.Bytes(), []byte("/GS gs")) {
		t.Fatal("saved native Square appearance stream references undefined /GS ExtGState")
	}
}

func TestMultiSelectListBoxClearAndBoundsValidation(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	// Multi-select list box (Ff bit 22 = 1<<21 = 2097152).
	listPDF := assemblePDFObjects([]string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R] /DR << /Font << /Helv 5 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Annots [4 0 R] /Resources << /Font << /Helv 5 0 R >> >> >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Ch /Ff 2097152 /T (tags) /Opt [(A) (B) (C)] /Rect [50 300 200 400] /P 3 0 R /F 4 /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	})
	doc, err := e.OpenBytes(ctx, 1, listPDF, "")
	if err != nil {
		t.Fatalf("OpenBytes listPDF: %v", err)
	}
	defer e.Close(doc)

	// Select options 0 and 2.
	if err := e.SetFormField(ctx, doc, 0, "tags", FormFieldValue{SelectedIndices: []int{0, 2}}); err != nil {
		t.Fatalf("SetFormField select: %v", err)
	}
	// Out-of-range index must return an error.
	if err := e.SetFormField(ctx, doc, 0, "tags", FormFieldValue{SelectedIndices: []int{99}}); err == nil {
		t.Fatal("SetFormField accepted out-of-range SelectedIndices [99]")
	}
	// Non-nil empty slice []int{} must clear all selections.
	if err := e.SetFormField(ctx, doc, 0, "tags", FormFieldValue{SelectedIndices: []int{}}); err != nil {
		t.Fatalf("SetFormField clear with []int{}: %v", err)
	}
	fields, err := e.ListFormFields(ctx, doc, 0)
	if err != nil || len(fields) != 1 {
		t.Fatalf("ListFormFields: %+v err=%v", fields, err)
	}
	if len(fields[0].Selected) != 0 {
		t.Fatalf("expected 0 selected options after clear, got %v", fields[0].Selected)
	}
	_ = io.EOF
}
