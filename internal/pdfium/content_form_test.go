package pdfium

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func TestInsertTextAndImageRoundTrip(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	beforeImg, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Size: image.Pt(300, 420)}, false)
	if err != nil {
		t.Fatalf("Render before: %v", err)
	}

	// Insert static text into page 0.
	if err := e.InsertText(ctx, doc, 0, TextInsertSpec{
		Position: PagePoint{X: 72, Y: 120},
		Text:     "Inserted MyGo Text\nSecond Line",
		FontSize: 16,
		Color:    RGBA{R: 10, G: 40, B: 140, A: 255},
	}, nil); err != nil {
		t.Fatalf("InsertText: %v", err)
	}

	// Insert a semi-transparent RGBA signature image into page 0.
	sig := image.NewNRGBA(image.Rect(0, 0, 80, 30))
	for x := 5; x < 75; x++ {
		for y := 10; y < 20; y++ {
			sig.SetNRGBA(x, y, color.NRGBA{R: 20, G: 120, B: 200, A: 220})
		}
	}
	if err := e.InsertImage(ctx, doc, 0, ImageInsertSpec{
		Rect:  PageRect{X: 72, Y: 200, W: 160, H: 60},
		Image: sig,
	}); err != nil {
		t.Fatalf("InsertImage: %v", err)
	}

	afterImg, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Revision: 1, Size: image.Pt(300, 420)}, false)
	if err != nil {
		t.Fatalf("Render after: %v", err)
	}
	if bytes.Equal(beforeImg.Pix, afterImg.Pix) {
		t.Fatal("rendered page unchanged after InsertText and InsertImage")
	}

	// Save, reopen, and verify inserted text is extractable by PDFium.
	var saved bytes.Buffer
	if err := e.Save(ctx, doc, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened, err := e.OpenBytes(ctx, 2, saved.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer e.Close(reopened)
	geom, err := e.ReadGeometry(ctx, reopened, 0)
	if err != nil {
		t.Fatalf("ReadGeometry: %v", err)
	}
	if !strings.Contains(geom.Text, "Inserted MyGo Text") {
		t.Fatalf("extracted text missing inserted line; got %q", geom.Text)
	}
}

// buildAcroFormPDF creates a minimal valid PDF with a TextField, CheckBox, and ComboBox.
func buildAcroFormPDF() []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R 5 0 R 6 0 R] /DR << /Font << /Helv 7 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 500] /Annots [4 0 R 5 0 R 6 0 R] /Resources << /Font << /Helv 7 0 R >> >> >>\nendobj\n",
		"4 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Tx /T (full_name) /TU (Full Name) /Rect [50 400 250 430] /P 3 0 R /F 4 /V (Initial) /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"5 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Btn /T (agree) /TU (Agree) /Rect [50 340 74 364] /P 3 0 R /F 4 /AS /Off /V /Off /AP << /N << /Yes 8 0 R /Off 9 0 R >> >> >>\nendobj\n",
		"6 0 obj\n<< /Type /Annot /Subtype /Widget /FT /Ch /Ff 131072 /T (country) /Opt [(USA) (China) (Japan)] /V (USA) /Rect [50 280 200 310] /P 3 0 R /F 4 /DA (/Helv 12 Tf 0 g) >>\nendobj\n",
		"7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		"8 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 24 24] /Length 22 >>\nstream\n0 0 1 rg 2 2 20 20 re f\nendstream\nendobj\n",
		"9 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 24 24] /Length 22 >>\nstream\n0 0 0 RG 1 1 22 22 re S\nendstream\nendobj\n",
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

func TestAcroFormListFillRenderAndSave(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, buildAcroFormPDF(), "")
	if err != nil {
		t.Fatalf("OpenBytes form PDF: %v", err)
	}
	defer e.Close(doc)

	fields, err := e.ListFormFields(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListFormFields: %v", err)
	}
	if len(fields) != 3 {
		t.Fatalf("got %d form fields, want 3: %+v", len(fields), fields)
	}

	beforeImg, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Size: image.Pt(400, 500)}, false)
	if err != nil {
		t.Fatalf("Render before form fill: %v", err)
	}

	// Fill text field, check box, and combo box programmatically.
	textVal := "Ada Lovelace"
	if err := e.SetFormField(ctx, doc, 0, "full_name", FormFieldValue{Text: &textVal}); err != nil {
		t.Fatalf("SetFormField text: %v", err)
	}
	checked := true
	if err := e.SetFormField(ctx, doc, 0, "agree", FormFieldValue{Checked: &checked}); err != nil {
		t.Fatalf("SetFormField checkbox: %v", err)
	}
	optIdx := 1
	if err := e.SetFormField(ctx, doc, 0, "country", FormFieldValue{OptionIndex: &optIdx}); err != nil {
		t.Fatalf("SetFormField combobox: %v", err)
	}

	afterImg, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Revision: 1, Size: image.Pt(400, 500)}, false)
	if err != nil {
		t.Fatalf("Render after form fill: %v", err)
	}
	if bytes.Equal(beforeImg.Pix, afterImg.Pix) {
		t.Fatal("rendered form page did not reflect updated field values")
	}

	// Save, reopen, and verify all three field values persisted.
	var saved bytes.Buffer
	if err := e.Save(ctx, doc, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save form PDF: %v", err)
	}
	reopened, err := e.OpenBytes(ctx, 2, saved.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen form PDF: %v", err)
	}
	defer e.Close(reopened)

	got, err := e.ListFormFields(ctx, reopened, 0)
	if err != nil {
		t.Fatalf("ListFormFields reopened: %v", err)
	}
	byName := make(map[string]FormField, len(got))
	for _, f := range got {
		byName[f.Name] = f
	}
	if byName["full_name"].Value != "Ada Lovelace" {
		t.Fatalf("full_name = %q, want %q", byName["full_name"].Value, "Ada Lovelace")
	}
	if !byName["agree"].Checked {
		t.Fatalf("agree.Checked = false, want true")
	}
	if byName["country"].Value != "China" {
		t.Fatalf("country = %q, want %q", byName["country"].Value, "China")
	}
}

// Regression guard for M1: listing form fields on a PDF with zero widgets must
// not eagerly initialize PDFium's form-fill environment.
func TestFormlessDocumentDoesNotInitializeFormEnv(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	fields, err := e.ListFormFields(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListFormFields: %v", err)
	}
	if len(fields) != 0 {
		t.Fatalf("expected 0 form fields on sample.pdf, got %d", len(fields))
	}
	if doc.formHandle != 0 {
		t.Fatal("form environment was eagerly initialized on a formless PDF")
	}
}

// Regression guard for permission enforcement: read-only permission flags must
// reject editing operations with ErrPermission.
func TestPermissionEnforcementRejectsDisallowedEdits(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	doc.modify = false
	doc.annotate = false
	doc.fillForms = false

	if err := e.AddAnnotation(ctx, doc, 0, Annotation{ID: "x", Subtype: AnnotText}, nil); !errors.Is(err, ErrPermission) {
		t.Fatalf("AddAnnotation without annotate perm = %v, want ErrPermission", err)
	}
	if _, err := e.RotatePages(ctx, doc, []int{0}, 1); !errors.Is(err, ErrPermission) {
		t.Fatalf("RotatePages without modify perm = %v, want ErrPermission", err)
	}
	if err := e.InsertText(ctx, doc, 0, TextInsertSpec{Text: "hi"}, nil); !errors.Is(err, ErrPermission) {
		t.Fatalf("InsertText without modify perm = %v, want ErrPermission", err)
	}
	val := "x"
	if err := e.SetFormField(ctx, doc, 0, "f", FormFieldValue{Text: &val}); !errors.Is(err, ErrPermission) {
		t.Fatalf("SetFormField without fillForms perm = %v, want ErrPermission", err)
	}
}
