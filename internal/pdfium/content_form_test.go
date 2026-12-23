package pdfium

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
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
	doc.assemble = false
	doc.annotate = false
	doc.fillForms = false
	doc.copy = false

	if err := e.AddAnnotation(ctx, doc, 0, Annotation{ID: "x", Subtype: AnnotText}, nil); !errors.Is(err, ErrPermission) {
		t.Fatalf("AddAnnotation without annotate perm = %v, want ErrPermission", err)
	}
	if _, err := e.RotatePages(ctx, doc, []int{0}, 1); !errors.Is(err, ErrPermission) {
		t.Fatalf("RotatePages without modify/assemble perm = %v, want ErrPermission", err)
	}
	if err := e.InsertText(ctx, doc, 0, TextInsertSpec{Text: "hi"}, nil); !errors.Is(err, ErrPermission) {
		t.Fatalf("InsertText without modify perm = %v, want ErrPermission", err)
	}
	val := "x"
	if err := e.SetFormField(ctx, doc, 0, "f", FormFieldValue{Text: &val}); !errors.Is(err, ErrPermission) {
		t.Fatalf("SetFormField without fillForms perm = %v, want ErrPermission", err)
	}
	var out bytes.Buffer
	if err := e.ExportPages(ctx, doc, &out, []int{0}, SaveOptions{}); !errors.Is(err, ErrPermission) {
		t.Fatalf("ExportPages without copy/modify perm = %v, want ErrPermission", err)
	}

	// ISO 32000-1 bit 11 (assemble) alone permits page assembly operations.
	doc.assemble = true
	if _, err := e.RotatePages(ctx, doc, []int{0}, 1); err != nil {
		t.Fatalf("RotatePages with assemble=true failed: %v", err)
	}
}

func TestRestrictedFixturePermissions(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	data, err := os.ReadFile(filepath.Join("..", "..", "pdf", "testdata", "restricted.pdf"))
	if err != nil {
		t.Fatalf("read restricted.pdf: %v", err)
	}
	doc, err := e.OpenBytes(ctx, 1, data, "café")
	if err != nil {
		t.Fatalf("OpenBytes restricted.pdf: %v", err)
	}
	defer e.Close(doc)

	// restricted.pdf clears the EXTRACT (copy) bit while retaining other permissions.
	if doc.CanCopy() {
		t.Fatal("expected restricted.pdf CanCopy() == false")
	}
}

func buildPDFWithInfoAndInheritedMediaBox() []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 300 400] >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		"5 0 obj\n<< /Length 44 >>\nstream\nBT /F1 14 Tf 40 320 Td (Inherited Box) Tj ET\nendstream\nendobj\n",
		"6 0 obj\n<< /Title (Spec Title) /Author (Ada) /Subject (Testing) /Keywords (go,pdf) /Creator (MyGo) /Producer (PDFium) >>\nendobj\n",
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
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R /Info 6 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return b.Bytes()
}

func TestReadMetadata(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, buildPDFWithInfoAndInheritedMediaBox(), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	meta, err := e.ReadMetadata(ctx, doc)
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if meta.Title != "Spec Title" || meta.Author != "Ada" || meta.Subject != "Testing" ||
		meta.Keywords != "go,pdf" || meta.Creator != "MyGo" || meta.Producer != "PDFium" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
}

func TestInheritedMediaBoxCropResetAndReader(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	raw := buildPDFWithInfoAndInheritedMediaBox()

	for _, viaReader := range []bool{false, true} {
		name := "Bytes"
		if viaReader {
			name = "Reader"
		}
		t.Run(name, func(t *testing.T) {
			var (
				doc *Document
				err error
			)
			if viaReader {
				doc, err = e.OpenReader(ctx, 1, bytes.NewReader(raw), int64(len(raw)), "", nil)
			} else {
				doc, err = e.OpenBytes(ctx, 1, raw, "")
			}
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer e.Close(doc)

			geom, err := e.ReadGeometry(ctx, doc, 0)
			if err != nil {
				t.Fatalf("ReadGeometry: %v", err)
			}
			if !strings.Contains(geom.Text, "Inherited Box") {
				t.Fatalf("missing inherited-box text: %q", geom.Text)
			}

			prev, _, err := e.CropPage(ctx, doc, 0, PageRect{X: 20, Y: 20, W: 160, H: 200})
			if err != nil {
				t.Fatalf("CropPage: %v", err)
			}
			if doc.Pages[0].Width != 160 || doc.Pages[0].Height != 200 {
				t.Fatalf("cropped size = %vx%v, want 160x200", doc.Pages[0].Width, doc.Pages[0].Height)
			}

			_, _, changed, err := e.ResetCrop(ctx, doc, []int{0})
			if err != nil {
				t.Fatalf("ResetCrop: %v", err)
			}
			if !changed {
				t.Fatal("first ResetCrop should report changed=true")
			}
			if doc.Pages[0].Width != 300 || doc.Pages[0].Height != 400 {
				t.Fatalf("restored size = %vx%v, want 300x400", doc.Pages[0].Width, doc.Pages[0].Height)
			}

			_, _, changedAgain, err := e.ResetCrop(ctx, doc, []int{0})
			if err != nil {
				t.Fatalf("second ResetCrop: %v", err)
			}
			if changedAgain {
				t.Fatal("second ResetCrop on uncropped page should report changed=false")
			}

			if _, err := e.RestoreCropStates(ctx, doc, []PageCropState{prev}); err != nil {
				t.Fatalf("RestoreCropStates: %v", err)
			}
			if doc.Pages[0].Width != 300 || doc.Pages[0].Height != 400 {
				t.Fatalf("RestoreCropStates size = %vx%v, want 300x400", doc.Pages[0].Width, doc.Pages[0].Height)
			}
		})
	}
}

func TestCircleLineImageAndTransparentFill(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	circle := Annotation{
		ID:          "circle-1",
		Subtype:     AnnotCircle,
		Rect:        PageRect{X: 40, Y: 40, W: 100, H: 80},
		Color:       RGBA{R: 220, G: 20, B: 20, A: 255},
		Interior:    RGBA{R: 20, G: 80, B: 220, A: 90},
		HasInterior: true,
		StrokeWidth: 2,
	}
	if err := e.AddAnnotation(ctx, doc, 0, circle, nil); err != nil {
		t.Fatalf("AddAnnotation circle: %v", err)
	}
	line := Annotation{
		ID:          "line-1",
		Subtype:     AnnotLine,
		LineStart:   PagePoint{X: 40, Y: 160},
		LineEnd:     PagePoint{X: 180, Y: 200},
		HasLine:     true,
		Color:       RGBA{R: 15, G: 130, B: 45, A: 255},
		StrokeWidth: 3,
	}
	if err := e.AddAnnotation(ctx, doc, 0, line, nil); err != nil {
		t.Fatalf("AddAnnotation line: %v", err)
	}

	stampImg := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		for y := range 20 {
			stampImg.SetNRGBA(x, y, color.NRGBA{R: 10, G: 160, B: 90, A: 255})
		}
	}
	imgAnnot := Annotation{
		ID:      "img-1",
		Subtype: AnnotStamp,
		IsImage: true,
		Rect:    PageRect{X: 50, Y: 220, W: 80, H: 40},
		Image:   stampImg,
	}
	if err := e.AddAnnotation(ctx, doc, 0, imgAnnot, nil); err != nil {
		t.Fatalf("AddAnnotation image: %v", err)
	}
	// Move the image stamp without re-supplying pixels: its appearance must persist.
	moved := imgAnnot
	moved.Image = nil
	moved.Rect.X += 30
	if err := e.UpdateAnnotation(ctx, doc, 0, moved, nil); err != nil {
		t.Fatalf("UpdateAnnotation moved image: %v", err)
	}

	var saved bytes.Buffer
	if err := e.Save(ctx, doc, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened, err := e.OpenBytes(ctx, 2, saved.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer e.Close(reopened)

	annots, err := e.ListAnnotations(ctx, reopened, 0)
	if err != nil {
		t.Fatalf("ListAnnotations: %v", err)
	}
	byID := make(map[string]Annotation, len(annots))
	for _, a := range annots {
		byID[a.ID] = a
	}
	if byID["circle-1"].Subtype != AnnotCircle || !byID["circle-1"].HasInterior {
		t.Fatalf("reopened circle = %+v", byID["circle-1"])
	}
	if byID["line-1"].Subtype != AnnotLine || byID["line-1"].Arrow {
		t.Fatalf("reopened line = %+v", byID["line-1"])
	}
	if !byID["img-1"].IsImage || byID["img-1"].Rect.X < 75 {
		t.Fatalf("reopened image stamp = %+v", byID["img-1"])
	}
}

func TestFontCacheAndRejectsTTC(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	ttcResolver := func(_, _ string) ([]byte, error) {
		return []byte("ttcf\x00\x01\x00\x00fake-collection"), nil
	}
	if err := e.InsertText(ctx, doc, 0, TextInsertSpec{
		Position: PagePoint{X: 40, Y: 80}, Text: "你好", FontSize: 14,
	}, ttcResolver); err == nil {
		t.Fatal("InsertText with .ttc font bytes should return an error")
	}

	for _, p := range []string{
		"/System/Library/Fonts/Supplemental/Arial Unicode.ttf",
		"/Library/Fonts/Arial Unicode.ttf",
		"/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttf",
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
	} {
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			continue
		}
		resolver := func(_, _ string) ([]byte, error) { return data, nil }
		for i := range 2 {
			if err := e.InsertText(ctx, doc, 0, TextInsertSpec{
				Position: PagePoint{X: 40, Y: float32(100 + i*30)},
				Text:     "Cached Font Café",
				FontSize: 14,
				Color:    RGBA{R: 0, G: 0, B: 0, A: 255},
			}, resolver); err != nil {
				t.Fatalf("InsertText #%d: %v", i, err)
			}
		}
		if len(doc.fonts) != 1 {
			t.Fatalf("expected 1 cached FPDF_FONT handle, got %d", len(doc.fonts))
		}
		break
	}
}

func buildRadioGroupPDF() []byte {
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R] >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 400] /Annots [5 0 R 6 0 R] >>\nendobj\n",
		"4 0 obj\n<< /FT /Btn /Ff 49152 /T (choice) /Kids [5 0 R 6 0 R] /V /Off >>\nendobj\n",
		"5 0 obj\n<< /Type /Annot /Subtype /Widget /Parent 4 0 R /Rect [40 300 64 324] /P 3 0 R /F 4 /AS /Off /AP << /N << /OptA 7 0 R /Off 8 0 R >> >> >>\nendobj\n",
		"6 0 obj\n<< /Type /Annot /Subtype /Widget /Parent 4 0 R /Rect [90 300 114 324] /P 3 0 R /F 4 /AS /Off /AP << /N << /OptB 7 0 R /Off 8 0 R >> >> >>\nendobj\n",
		"7 0 obj\n<< /Type /XObject /Subtype /Form /BBox [0 0 24 24] /Length 22 >>\nstream\n0 0 1 rg 4 4 16 16 re f\nendstream\nendobj\n",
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

func TestRadioButtonGroupSelection(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, buildRadioGroupPDF(), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	fields, err := e.ListFormFields(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListFormFields: %v", err)
	}
	if len(fields) != 2 {
		t.Fatalf("got %d radio widgets, want 2: %+v", len(fields), fields)
	}
	if fields[0].Index == fields[1].Index {
		t.Fatalf("radio widgets must expose distinct Index values: %+v", fields)
	}
	checked := true
	idx := fields[1].Index
	if err := e.SetFormField(ctx, doc, 0, "choice", FormFieldValue{Checked: &checked, WidgetIndex: &idx}); err != nil {
		t.Fatalf("SetFormField radio #2: %v", err)
	}
	var saved bytes.Buffer
	if err := e.Save(ctx, doc, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened, err := e.OpenBytes(ctx, 2, saved.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer e.Close(reopened)
	after, err := e.ListFormFields(ctx, reopened, 0)
	if err != nil {
		t.Fatalf("ListFormFields reopened: %v", err)
	}
	if len(after) != 2 || after[0].Checked || !after[1].Checked {
		t.Fatalf("expected second radio button checked after save/reopen, got %+v", after)
	}
}

type failingWriter struct {
	limit int
	wrote int
	err   error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.wrote+len(p) > w.limit {
		return 0, w.err
	}
	w.wrote += len(p)
	return len(p), nil
}

func TestSaveWriterErrorAndVersion(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	wantErr := errors.New("disk full")
	fw := &failingWriter{limit: 32, err: wantErr}
	if err := e.Save(ctx, doc, fw, SaveOptions{}); !errors.Is(err, wantErr) {
		t.Fatalf("Save with failing writer = %v, want %v", err, wantErr)
	}

	var buf bytes.Buffer
	if err := e.Save(ctx, doc, &buf, SaveOptions{Version: 17}); err != nil {
		t.Fatalf("Save version 1.7: %v", err)
	}
	if !bytes.HasPrefix(buf.Bytes(), []byte("%PDF-1.7")) {
		t.Fatalf("expected %%PDF-1.7 header, got %q", buf.Bytes()[:min(16, buf.Len())])
	}
}

func buildBlankPDF(w, h float32) []byte {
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

func nonWhiteBounds(img *image.RGBA) image.Rectangle {
	b := img.Bounds()
	minX, minY := b.Max.X, b.Max.Y
	maxX, maxY := -1, -1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if c.R < 250 || c.G < 250 || c.B < 250 {
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x > maxX {
					maxX = x
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < minX {
		return image.Rectangle{}
	}
	return image.Rect(minX, minY, maxX+1, maxY+1)
}

func TestShapeRenderedPixelAlignment(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()

	cases := []struct {
		name string
		spec Annotation
		want image.Rectangle
	}{
		{
			name: "Rect",
			spec: Annotation{
				ID: "r1", Subtype: AnnotSquare,
				Rect:  PageRect{X: 50, Y: 60, W: 120, H: 80},
				Color: RGBA{R: 220, G: 20, B: 20, A: 255}, StrokeWidth: 4,
			},
			want: image.Rect(50, 60, 170, 140),
		},
		{
			name: "Circle",
			spec: Annotation{
				ID: "c1", Subtype: AnnotCircle,
				Rect:  PageRect{X: 50, Y: 60, W: 120, H: 80},
				Color: RGBA{R: 20, G: 20, B: 220, A: 255}, StrokeWidth: 4,
			},
			want: image.Rect(50, 60, 170, 140),
		},
		{
			name: "Line",
			spec: Annotation{
				ID: "l1", Subtype: AnnotLine, HasLine: true,
				LineStart: PagePoint{X: 50, Y: 60}, LineEnd: PagePoint{X: 170, Y: 140},
				Color: RGBA{R: 20, G: 180, B: 20, A: 255}, StrokeWidth: 4,
			},
			want: image.Rect(48, 58, 172, 142),
		},
		{
			name: "Arrow",
			spec: Annotation{
				ID: "a1", Subtype: AnnotStamp, HasLine: true, Arrow: true,
				LineStart: PagePoint{X: 50, Y: 100}, LineEnd: PagePoint{X: 170, Y: 100},
				Color: RGBA{R: 20, G: 180, B: 20, A: 255}, StrokeWidth: 4,
			},
			want: image.Rect(48, 90, 172, 110),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := e.OpenBytes(ctx, 1, buildBlankPDF(300, 300), "")
			if err != nil {
				t.Fatalf("OpenBytes: %v", err)
			}
			defer e.Close(doc)
			if err := e.AddAnnotation(ctx, doc, 0, tc.spec, nil); err != nil {
				t.Fatalf("AddAnnotation: %v", err)
			}
			img, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Size: image.Pt(300, 300)}, false)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			got := nonWhiteBounds(img)
			t.Logf("%s rendered pixel bounds = %v (want ~%v)", tc.name, got, tc.want)
			if absInt(got.Min.X-tc.want.Min.X) > 2 || absInt(got.Min.Y-tc.want.Min.Y) > 2 ||
				absInt(got.Max.X-tc.want.Max.X) > 2 || absInt(got.Max.Y-tc.want.Max.Y) > 2 {
				t.Errorf("%s shifted/deformed: got %v, want ~%v", tc.name, got, tc.want)
			}
		})
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
