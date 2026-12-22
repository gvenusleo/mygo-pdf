package pdf

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

func TestEditInteractiveFormIMEInput(t *testing.T) {
	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.LoadBytes(t.Context(), buildTestFormPDF(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.cache[0].frame != nil && len(ed.formFields[0]) == 2 })

	pageRect, ok := view.Find("Page 1")
	if !ok {
		t.Fatal("Page 1 not found")
	}
	// Text field "name" is at PDF [40, 400, 240, 430] on 400x500 -> displayed Y in [70, 100].
	tx, ty := v.pageToViewPoint(0, PagePoint{X: 120, Y: 85}, pageRect)
	view.ClickAt(ui.Point{X: tx, Y: ty})
	await(t, updates, view, func() bool { return ed.formTextFocused })

	client := viewerCommandClient{v: v}
	if client.ReadOnly() || client.NoInputMethod() {
		t.Fatal("focused form text field should enable TextInputClient IME")
	}
	prevRev := v.State().Edit.Revision
	client.ReplaceText(nil, " Smith")
	await(t, updates, view, func() bool { return v.State().Edit.Revision > prevRev })
	ed.blurFormFocus()

	var fields []FormField
	done := false
	ed.ReadFormFields(t.Context(), 1, func(f []FormField, err error) {
		fields, done = f, true
	})
	await(t, updates, view, func() bool { return done })
	found := false
	for _, f := range fields {
		if f.Name == "name" && strings.Contains(f.Value, "Smith") {
			found = true
		}
	}
	if !found {
		t.Fatalf("IME input not applied to form field; fields=%+v", fields)
	}
}

func TestEditCJKFontResolverRoundTrip(t *testing.T) {
	fontPath := findSystemCJKFont()
	if fontPath == "" {
		t.Skip("no system TrueType CJK font available on this host")
	}
	fontBytes, err := os.ReadFile(fontPath)
	if err != nil {
		t.Skipf("cannot read font %s: %v", fontPath, err)
	}

	v, ed, view, updates := newEditableTestViewer(t, 1)
	v.options.FontResolver = func(family, sample string) ([]byte, error) {
		return fontBytes, nil
	}
	if err := ed.InsertText(t.Context(), 1, TextInsertSpec{
		Position: PagePoint{X: 40, Y: 100},
		Text:     "你好 PDFium",
		FontSize: 16,
		Color:    RGBA{R: 10, G: 10, B: 10, A: 255},
	}); err != nil {
		t.Fatalf("InsertText CJK: %v", err)
	}
	await(t, updates, view, func() bool { return v.State().Edit.Revision == 1 })
	if v.State().Edit.Err != nil {
		t.Fatalf("CJK insert error: %v", v.State().Edit.Err)
	}
	var saved bytes.Buffer
	done := false
	ed.Save(t.Context(), &saved, SaveOptions{}, func(err error) {
		if err != nil {
			t.Errorf("Save CJK: %v", err)
		}
		done = true
	})
	await(t, updates, view, func() bool { return done })
	v.LoadBytes(t.Context(), saved.Bytes(), OpenDocument)
	await(t, updates, view, func() bool { return v.document == 2 && v.metadata[0].data != nil })
	if !strings.Contains(v.metadata[0].data.Text, "你好") {
		t.Fatalf("reopened PDF text missing CJK characters: %q", v.metadata[0].data.Text)
	}
}

func findSystemCJKFont() string {
	candidates := []string{
		"/System/Library/Fonts/STHeiti Light.ttc",
		"/System/Library/Fonts/Supplemental/Arial Unicode.ttf",
		"/Library/Fonts/Arial Unicode.ttf",
		"/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttc",
		"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			// Skip TTC collections because FPDFText_LoadFont expects standalone TTF/OTF.
			if strings.HasSuffix(strings.ToLower(p), ".ttf") || strings.HasSuffix(strings.ToLower(p), ".otf") {
				return p
			}
		}
	}
	return ""
}

func TestEditErrorHandlingInvalidPagesAndClosedViewer(t *testing.T) {
	v, ed, _, _ := newEditableTestViewer(t, 2)
	if _, err := ed.AddAnnotation(t.Context(), 0, AnnotationSpec{Kind: AnnotationNote}); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("AddAnnotation(page 0) = %v, want ErrInvalidPage", err)
	}
	if _, err := ed.AddAnnotation(t.Context(), 99, AnnotationSpec{Kind: AnnotationNote}); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("AddAnnotation(page 99) = %v, want ErrInvalidPage", err)
	}
	if err := ed.DeletePages(t.Context(), []int{1, 2}); err == nil {
		t.Fatal("DeletePages deleting every page should fail")
	}
	v.Close()
	if v.Editor() != nil {
		t.Fatal("closed viewer must return nil Editor")
	}
	if err := ed.RotatePages(t.Context(), []int{1}, 1); !errors.Is(err, ErrNotEditable) {
		t.Fatalf("RotatePages on closed viewer = %v, want ErrNotEditable", err)
	}
}

func BenchmarkEditInkThinning(b *testing.B) {
	pts := make([]PagePoint, 200)
	for i := range pts {
		pts[i] = PagePoint{X: float32(i) * 1.5, Y: float32(i%7) * 0.4}
	}
	for b.Loop() {
		_ = thinInkStroke(pts, 0.75)
	}
}

func BenchmarkEditSinglePageAnnot100Pages(b *testing.B) {
	loader := testEngine(&testing.T{})
	eng, err := loader()
	if err != nil {
		b.Skip(err)
	}
	doc, err := eng.OpenBytes(b.Context(), 1, samplePDF(100), "")
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close(doc)

	spec := AnnotationSpec{
		Kind:        AnnotationRect,
		Rect:        PageRect{X: 30, Y: 30, W: 80, H: 40},
		Color:       RGBA{R: 220, G: 40, B: 40, A: 255},
		StrokeWidth: 2,
	}
	pdfSpec, _ := toPDFiumAnnotation("bench-rect", 0, spec)
	if err := eng.AddAnnotation(b.Context(), doc, 0, pdfSpec, nil); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		pdfSpec.Rect.X = 30 + float32(b.N%20)
		if err := eng.UpdateAnnotation(b.Context(), doc, 0, pdfSpec, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEditSaveFullVsIncremental(b *testing.B) {
	loader := testEngine(&testing.T{})
	eng, err := loader()
	if err != nil {
		b.Skip(err)
	}
	doc, err := eng.OpenBytes(b.Context(), 1, samplePDF(50), "")
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close(doc)

	pdfSpec, _ := toPDFiumAnnotation("bench-save", 0, AnnotationSpec{
		Kind: AnnotationNote, Rect: PageRect{X: 40, Y: 40, W: 24, H: 24},
		Color: RGBA{R: 255, G: 200, B: 0, A: 255}, Contents: "note",
	})
	if err := eng.AddAnnotation(b.Context(), doc, 0, pdfSpec, nil); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		inc  bool
	}{
		{"Full", false},
		{"Incremental", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var buf bytes.Buffer
			for b.Loop() {
				buf.Reset()
				if err := eng.Save(b.Context(), doc, &buf, pdfium.SaveOptions{Incremental: tc.inc}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
