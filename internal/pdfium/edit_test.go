package pdfium

import (
	"bytes"
	"context"
	"errors"
	"image"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func loadTestEngine(t *testing.T) *Engine {
	t.Helper()
	name, err := LibraryName()
	if err != nil {
		t.Skip(err)
	}
	path := os.Getenv("MYGO_PDF_TEST_LIBRARY")
	if path == "" {
		path, err = filepath.Abs(filepath.Join("..", "..", "build", "test-resources", runtime.GOOS+"-"+runtime.GOARCH, "pdfium", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); os.IsNotExist(err) && os.Getenv("MYGO_PDF_REQUIRE_INTEGRATION") != "1" {
			t.Skipf("PDFium test library not found at %s", path)
		}
	}
	e, err := LoadEngine(path)
	if err != nil {
		t.Fatalf("LoadEngine: %v", err)
	}
	return e
}

func loadSamplePDF(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "viewer", "sample.pdf"))
	if err != nil {
		t.Fatalf("read sample.pdf: %v", err)
	}
	return data
}

func TestPageTransformRoundTrip(t *testing.T) {
	boxes := [][4]float32{
		{0, 0, 612, 792},
		{36, 48, 576, 744},
		{-20, -10, 400, 600},
	}
	points := []PagePoint{
		{0, 0},
		{10, 20},
		{123.5, 456.25},
	}
	for _, b := range boxes {
		for rot := range 4 {
			tr := NewPageTransform(b[0], b[1], b[2], b[3], rot)
			size := tr.DisplaySize()
			if size.Width <= 0 || size.Height <= 0 {
				t.Fatalf("invalid display size %+v for rot %d", size, rot)
			}
			for _, p := range points {
				ux, uy := tr.PageToPDF(p)
				back := tr.PDFToPage(ux, uy)
				if math.Abs(float64(back.X-p.X)) > 1e-4 || math.Abs(float64(back.Y-p.Y)) > 1e-4 {
					t.Fatalf("rot=%d box=%v point=%+v -> (%f,%f) -> %+v", rot, b, p, ux, uy, back)
				}
			}
			r := PageRect{X: 25, Y: 40, W: 110, H: 60}
			backR := tr.PDFToRect(tr.RectToPDF(r))
			if math.Abs(float64(backR.X-r.X)) > 1e-4 || math.Abs(float64(backR.Y-r.Y)) > 1e-4 ||
				math.Abs(float64(backR.W-r.W)) > 1e-4 || math.Abs(float64(backR.H-r.H)) > 1e-4 {
				t.Fatalf("rot=%d rect %+v round-trip got %+v", rot, r, backR)
			}
		}
	}
}

func TestAnnotationsRoundTripAndRender(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	baseKey := render.Key{Document: 1, Page: 0, Size: image.Pt(300, 420)}
	beforeImg, err := e.Render(ctx, doc, baseKey, false)
	if err != nil {
		t.Fatalf("Render before: %v", err)
	}

	specs := []Annotation{
		{
			ID:      "annot-hl",
			Subtype: AnnotHighlight,
			Color:   RGBA{255, 230, 0, 128},
			Quads: []PageQuad{{
				{50, 80}, {220, 80}, {50, 100}, {220, 100},
			}},
		},
		{
			ID:      "annot-ul",
			Subtype: AnnotUnderline,
			Color:   RGBA{0, 120, 255, 255},
			Quads: []PageQuad{{
				{50, 110}, {200, 110}, {50, 126}, {200, 126},
			}},
		},
		{
			ID:      "annot-so",
			Subtype: AnnotStrikeout,
			Color:   RGBA{220, 40, 40, 255},
			Quads: []PageQuad{{
				{50, 136}, {200, 136}, {50, 152}, {200, 152},
			}},
		},
		{
			ID:       "annot-note",
			Subtype:  AnnotText,
			Rect:     PageRect{X: 260, Y: 80, W: 24, H: 24},
			Color:    RGBA{255, 200, 0, 255},
			Contents: "Review comment — 批注内容",
		},
		{
			ID:          "annot-ink",
			Subtype:     AnnotInk,
			Color:       RGBA{20, 160, 80, 255},
			StrokeWidth: 3,
			Strokes:     [][]PagePoint{{{60, 200}, {120, 230}, {190, 210}}},
		},
		{
			ID:          "annot-rect",
			Subtype:     AnnotSquare,
			Rect:        PageRect{X: 60, Y: 260, W: 140, H: 60},
			Color:       RGBA{200, 40, 40, 255},
			Interior:    RGBA{255, 220, 220, 96},
			HasInterior: true,
			StrokeWidth: 2,
		},
		{
			ID:          "annot-arrow",
			Subtype:     AnnotLine,
			Arrow:       true,
			Color:       RGBA{30, 80, 220, 255},
			StrokeWidth: 2.5,
			LineStart:   PagePoint{X: 60, Y: 360},
			LineEnd:     PagePoint{X: 220, Y: 390},
			HasLine:     true,
		},
		{
			ID:       "annot-ft",
			Subtype:  AnnotFreeText,
			Rect:     PageRect{X: 60, Y: 420, W: 180, H: 36},
			Color:    RGBA{20, 20, 20, 255},
			FontSize: 14,
			Contents: "Hello PDFium",
		},
	}

	for _, s := range specs {
		if err := e.AddAnnotation(ctx, doc, 0, s, nil); err != nil {
			t.Fatalf("AddAnnotation(%s): %v", s.ID, err)
		}
	}

	// Verify rendered pixels actually changed after adding annotations.
	afterImg, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Revision: 1, Size: image.Pt(300, 420)}, false)
	if err != nil {
		t.Fatalf("Render after: %v", err)
	}
	if bytes.Equal(beforeImg.Pix, afterImg.Pix) {
		t.Fatal("rendered page did not change after adding annotations")
	}

	// Update and delete one annotation, then save and reopen to verify persistence.
	updatedNote := specs[3]
	updatedNote.Rect.X = 300
	updatedNote.Contents = "Updated 批注"
	if err := e.UpdateAnnotation(ctx, doc, 0, updatedNote, nil); err != nil {
		t.Fatalf("UpdateAnnotation: %v", err)
	}
	if err := e.DeleteAnnotation(ctx, doc, 0, "annot-so"); err != nil {
		t.Fatalf("DeleteAnnotation: %v", err)
	}

	for _, incremental := range []bool{false, true} {
		var buf bytes.Buffer
		if err := e.Save(ctx, doc, &buf, SaveOptions{Incremental: incremental}); err != nil {
			t.Fatalf("Save(incremental=%v): %v", incremental, err)
		}
		reopened, err := e.OpenBytes(ctx, 2, buf.Bytes(), "")
		if err != nil {
			t.Fatalf("reopen(incremental=%v): %v", incremental, err)
		}
		annots, err := e.ListAnnotations(ctx, reopened, 0)
		e.Close(reopened)
		if err != nil {
			t.Fatalf("ListAnnotations(incremental=%v): %v", incremental, err)
		}
		byID := make(map[string]Annotation, len(annots))
		for _, a := range annots {
			byID[a.ID] = a
		}
		if _, exists := byID["annot-so"]; exists {
			t.Fatalf("deleted annotation annot-so still present (incremental=%v)", incremental)
		}
		for _, wantID := range []string{"annot-hl", "annot-ul", "annot-note", "annot-ink", "annot-rect", "annot-arrow", "annot-ft"} {
			if _, ok := byID[wantID]; !ok {
				t.Fatalf("missing annotation %s after save(incremental=%v)", wantID, incremental)
			}
		}
		if got := byID["annot-note"].Contents; got != "Updated 批注" {
			t.Fatalf("note contents = %q, want %q", got, "Updated 批注")
		}
		if math.Abs(float64(byID["annot-note"].Rect.X-300)) > 1 {
			t.Fatalf("note X = %f, want ~300", byID["annot-note"].Rect.X)
		}
		if len(byID["annot-hl"].Quads) != 1 {
			t.Fatalf("highlight quads = %d, want 1", len(byID["annot-hl"].Quads))
		}
		if len(byID["annot-ink"].Strokes) != 1 || len(byID["annot-ink"].Strokes[0]) != 3 {
			t.Fatalf("ink strokes = %+v, want 1 stroke with 3 points", byID["annot-ink"].Strokes)
		}
		if !byID["annot-arrow"].Arrow || !byID["annot-arrow"].HasLine {
			t.Fatalf("arrow metadata lost: %+v", byID["annot-arrow"])
		}
	}
}

func TestEachAnnotationTypeRendersVisibly(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()

	cases := []struct {
		name string
		spec Annotation
	}{
		{
			name: "highlight",
			spec: Annotation{
				ID: "vis-hl", Subtype: AnnotHighlight, Color: RGBA{255, 214, 10, 128},
				Quads: []PageQuad{{{50, 80}, {220, 80}, {50, 105}, {220, 105}}},
			},
		},
		{
			name: "underline",
			spec: Annotation{
				ID: "vis-ul", Subtype: AnnotUnderline, Color: RGBA{37, 99, 235, 255},
				Quads: []PageQuad{{{50, 80}, {220, 80}, {50, 105}, {220, 105}}},
			},
		},
		{
			name: "strikeout",
			spec: Annotation{
				ID: "vis-so", Subtype: AnnotStrikeout, Color: RGBA{220, 38, 38, 255},
				Quads: []PageQuad{{{50, 80}, {220, 80}, {50, 105}, {220, 105}}},
			},
		},
		{
			name: "note",
			spec: Annotation{
				ID: "vis-note", Subtype: AnnotText, Rect: PageRect{X: 80, Y: 80, W: 24, H: 24},
				Color: RGBA{255, 204, 0, 255}, Contents: "Hello",
			},
		},
		{
			name: "ink",
			spec: Annotation{
				ID: "vis-ink", Subtype: AnnotInk, Color: RGBA{220, 38, 38, 255}, StrokeWidth: 3,
				Strokes: [][]PagePoint{{{60, 100}, {160, 140}, {240, 110}}},
			},
		},
		{
			name: "rect-opaque",
			spec: Annotation{
				ID: "vis-rect-opaque", Subtype: AnnotSquare, Rect: PageRect{X: 60, Y: 100, W: 140, H: 80},
				Color: RGBA{37, 99, 235, 255}, StrokeWidth: 2,
			},
		},
		{
			name: "rect-translucent",
			spec: Annotation{
				ID: "vis-rect-alpha", Subtype: AnnotSquare, Rect: PageRect{X: 60, Y: 100, W: 140, H: 80},
				Color: RGBA{220, 38, 38, 140}, Interior: RGBA{255, 214, 10, 100}, HasInterior: true, StrokeWidth: 2,
			},
		},
		{
			name: "rect-translucent-no-fill",
			spec: Annotation{
				ID: "vis-rect-alpha-nofill", Subtype: AnnotSquare, Rect: PageRect{X: 60, Y: 100, W: 140, H: 80},
				Color: RGBA{37, 99, 235, 140}, StrokeWidth: 2,
			},
		},
		{
			name: "arrow",
			spec: Annotation{
				ID: "vis-arrow", Subtype: AnnotLine, Arrow: true, Color: RGBA{220, 38, 38, 255}, StrokeWidth: 2.5,
				LineStart: PagePoint{X: 60, Y: 120}, LineEnd: PagePoint{X: 220, Y: 180}, HasLine: true,
			},
		},
		{
			name: "freetext",
			spec: Annotation{
				ID: "vis-ft", Subtype: AnnotFreeText, Rect: PageRect{X: 60, Y: 120, W: 180, H: 40},
				Color: RGBA{20, 20, 20, 255}, FontSize: 14, Contents: "Hello PDFium",
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := e.OpenBytes(ctx, uint64(100+i), loadSamplePDF(t), "")
			if err != nil {
				t.Fatalf("OpenBytes: %v", err)
			}
			defer e.Close(doc)
			if _, err := e.InsertBlankPage(ctx, doc, 1, render.PageSize{Width: 300, Height: 300}); err != nil {
				t.Fatalf("InsertBlankPage: %v", err)
			}
			blankIdx := 1
			before, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: blankIdx, Size: image.Pt(300, 300)}, false)
			if err != nil {
				t.Fatalf("Render before: %v", err)
			}
			if err := e.AddAnnotation(ctx, doc, blankIdx, tc.spec, nil); err != nil {
				t.Fatalf("AddAnnotation: %v", err)
			}
			after, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: blankIdx, Revision: 1, Size: image.Pt(300, 300)}, false)
			if err != nil {
				t.Fatalf("Render after: %v", err)
			}
			if bytes.Equal(before.Pix, after.Pix) {
				t.Fatalf("%s rendered zero changed pixels!", tc.name)
			}
			// Also verify round-trip through ListAnnotations + UpdateAnnotation + Delete + re-Add.
			list, err := e.ListAnnotations(ctx, doc, blankIdx)
			if err != nil || len(list) != 1 {
				t.Fatalf("ListAnnotations: len=%d err=%v", len(list), err)
			}
			moved := list[0]
			moved.Rect.X += 10
			if moved.HasLine {
				moved.LineStart.X += 10
				moved.LineEnd.X += 10
			}
			if moved.Subtype == AnnotFreeText {
				moved.Contents = "Updated Text"
			}
			if err := e.UpdateAnnotation(ctx, doc, blankIdx, moved, nil); err != nil {
				t.Fatalf("UpdateAnnotation: %v", err)
			}
			updated, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: blankIdx, Revision: 2, Size: image.Pt(300, 300)}, false)
			if err != nil {
				t.Fatalf("Render updated: %v", err)
			}
			if bytes.Equal(before.Pix, updated.Pix) {
				t.Fatalf("%s rendered zero changed pixels after UpdateAnnotation! listed=%+v", tc.name, list[0])
			}
			if err := e.DeleteAnnotation(ctx, doc, blankIdx, moved.ID); err != nil {
				t.Fatalf("DeleteAnnotation: %v", err)
			}
			if err := e.AddAnnotation(ctx, doc, blankIdx, moved, nil); err != nil {
				t.Fatalf("re-AddAnnotation: %v", err)
			}
			restored, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: blankIdx, Revision: 3, Size: image.Pt(300, 300)}, false)
			if err != nil {
				t.Fatalf("Render restored: %v", err)
			}
			if bytes.Equal(before.Pix, restored.Pix) {
				t.Fatalf("%s rendered zero changed pixels after Delete+re-Add (Undo path)! listed=%+v", tc.name, list[0])
			}
		})
	}
}

func TestFreeTextWordWrapping(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 201, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)
	if _, err := e.InsertBlankPage(ctx, doc, 1, render.PageSize{Width: 300, Height: 300}); err != nil {
		t.Fatalf("InsertBlankPage: %v", err)
	}
	// Narrow box forces wrapping onto at least 2 lines; verify pixels appear on
	// the lower line area as well as the top line area.
	spec := Annotation{
		ID:       "wrap-ft",
		Subtype:  AnnotFreeText,
		Rect:     PageRect{X: 20, Y: 20, W: 70, H: 120},
		Color:    RGBA{10, 10, 10, 255},
		FontSize: 14,
		Contents: "Alpha Beta Gamma Delta Epsilon",
	}
	if err := e.AddAnnotation(ctx, doc, 1, spec, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	img, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: 1, Size: image.Pt(300, 300)}, false)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	// Line 0 baseline is around y=38; wrapped line 2+ reaches below y=58.
	darkBelow := 0
	for y := 56; y < 130; y++ {
		for x := 20; x < 95; x++ {
			c := img.RGBAAt(x, y)
			if c.R < 200 || c.G < 200 || c.B < 200 {
				darkBelow++
			}
		}
	}
	if darkBelow == 0 {
		t.Fatal("narrow FreeText did not wrap onto a second line")
	}

	// A short box (H: 24) must auto-expand its stored Rect.H so wrapped lines are not clipped.
	shortSpec := Annotation{
		ID:       "wrap-ft-short",
		Subtype:  AnnotFreeText,
		Rect:     PageRect{X: 120, Y: 20, W: 70, H: 24},
		Color:    RGBA{10, 10, 10, 255},
		FontSize: 14,
		Contents: "Alpha Beta Gamma Delta Epsilon",
	}
	if err := e.AddAnnotation(ctx, doc, 1, shortSpec, nil); err != nil {
		t.Fatalf("AddAnnotation shortSpec: %v", err)
	}
	list, err := e.ListAnnotations(ctx, doc, 1)
	if err != nil {
		t.Fatalf("ListAnnotations: %v", err)
	}
	var gotShort Annotation
	for _, a := range list {
		if a.ID == "wrap-ft-short" {
			gotShort = a
		}
	}
	if gotShort.Rect.H <= 40 {
		t.Fatalf("short wrapped FreeText did not auto-expand height: rect=%+v", gotShort.Rect)
	}
}

func TestRenderWithoutAnnotationHidesTargetOnly(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 199, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)
	if _, err := e.InsertBlankPage(ctx, doc, 1, render.PageSize{Width: 300, Height: 300}); err != nil {
		t.Fatalf("InsertBlankPage: %v", err)
	}
	key := render.Key{Document: doc.ID, Page: 1, Size: image.Pt(300, 300)}
	if err := e.AddAnnotation(ctx, doc, 1, Annotation{
		ID: "keep-box", Subtype: AnnotSquare, Rect: PageRect{X: 20, Y: 20, W: 80, H: 60},
		Color: RGBA{37, 99, 235, 255}, StrokeWidth: 3,
	}, nil); err != nil {
		t.Fatalf("AddAnnotation keep: %v", err)
	}
	withKeepOnly, err := e.Render(ctx, doc, key, false)
	if err != nil {
		t.Fatalf("Render keep-only: %v", err)
	}
	if err := e.AddAnnotation(ctx, doc, 1, Annotation{
		ID: "hide-arrow", Subtype: AnnotLine, Arrow: true, Color: RGBA{220, 38, 38, 255}, StrokeWidth: 3,
		LineStart: PagePoint{X: 40, Y: 220}, LineEnd: PagePoint{X: 240, Y: 140}, HasLine: true,
	}, nil); err != nil {
		t.Fatalf("AddAnnotation hide: %v", err)
	}
	withBoth, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: 1, Revision: 1, Size: image.Pt(300, 300)}, false)
	if err != nil {
		t.Fatalf("Render both: %v", err)
	}
	if bytes.Equal(withKeepOnly.Pix, withBoth.Pix) {
		t.Fatal("adding hide-arrow did not change pixels")
	}
	hidden, err := e.RenderWithoutAnnotation(ctx, doc, key, "hide-arrow")
	if err != nil {
		t.Fatalf("RenderWithoutAnnotation: %v", err)
	}
	if !bytes.Equal(withKeepOnly.Pix, hidden.Pix) {
		t.Fatal("RenderWithoutAnnotation did not match page with only keep-box")
	}
	after, err := e.Render(ctx, doc, render.Key{Document: doc.ID, Page: 1, Revision: 2, Size: image.Pt(300, 300)}, false)
	if err != nil {
		t.Fatalf("Render after: %v", err)
	}
	if !bytes.Equal(withBoth.Pix, after.Pix) {
		t.Fatal("RenderWithoutAnnotation mutated document annotation flags")
	}
}

func TestStashAndRestorePage(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	ids, err := e.StashPages(ctx, doc, []int{0})
	if err != nil || len(ids) != 1 {
		t.Fatalf("StashPages: ids=%v err=%v", ids, err)
	}
	// Mutate page 0 by adding an annotation, then restore from stash.
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID: "temp-note", Subtype: AnnotText, Rect: PageRect{X: 50, Y: 50, W: 24, H: 24},
		Color: RGBA{255, 0, 0, 255}, Contents: "temporary",
	}, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	if _, err := e.RestoreStashedPages(ctx, doc, []int{0}, ids, true); err != nil {
		t.Fatalf("RestoreStashedPages: %v", err)
	}
	annots, err := e.ListAnnotations(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListAnnotations: %v", err)
	}
	for _, a := range annots {
		if a.ID == "temp-note" {
			t.Fatal("restored page still contains temp-note")
		}
	}
	e.DropStashedPages(doc, ids)
}

func TestSaveRespectsContextCancellation(t *testing.T) {
	e := loadTestEngine(t)
	doc, err := e.OpenBytes(t.Context(), 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var buf bytes.Buffer
	err = e.Save(ctx, doc, &buf, SaveOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Save with canceled ctx = %v, want context.Canceled", err)
	}
}

func TestArrowEndpointsSurviveRotateAndCrop(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 202, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)
	if _, err := e.InsertBlankPage(ctx, doc, 1, render.PageSize{Width: 300, Height: 400}); err != nil {
		t.Fatalf("InsertBlankPage: %v", err)
	}
	spec := Annotation{
		ID: "rot-arrow", Subtype: AnnotLine, Arrow: true, HasLine: true,
		Color: RGBA{220, 38, 38, 255}, StrokeWidth: 2,
		LineStart: PagePoint{X: 60, Y: 80}, LineEnd: PagePoint{X: 180, Y: 80},
	}
	if err := e.AddAnnotation(ctx, doc, 1, spec, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	if _, err := e.RotatePages(ctx, doc, []int{1}, 1); err != nil {
		t.Fatalf("RotatePages: %v", err)
	}
	list, err := e.ListAnnotations(ctx, doc, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListAnnotations after rotate: len=%d err=%v", len(list), err)
	}
	// After 90° CW rotation on 300x400, horizontal (60,80)->(180,80) becomes vertical at X≈320, Y=60..180.
	a := list[0]
	if math.Abs(float64(a.LineStart.X-320)) > 2 || math.Abs(float64(a.LineEnd.X-320)) > 2 ||
		math.Abs(float64(a.LineStart.Y-60)) > 2 || math.Abs(float64(a.LineEnd.Y-180)) > 2 {
		t.Fatalf("rotated arrow endpoints drifted: start=%+v end=%+v rect=%+v", a.LineStart, a.LineEnd, a.Rect)
	}
}

func TestRenderAnnotDragLayersSpriteAndAlpha(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 203, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	// Place a translucent red rect AND a FreeText right on top of sample.pdf page 0 (which has page text).
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID: "drag-rect", Subtype: AnnotSquare,
		Rect:        PageRect{X: 40, Y: 40, W: 100, H: 60},
		Color:       RGBA{220, 20, 20, 128},
		Interior:    RGBA{220, 20, 20, 128},
		HasInterior: true,
		StrokeWidth: 2,
	}, nil); err != nil {
		t.Fatalf("AddAnnotation rect: %v", err)
	}
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID: "drag-text", Subtype: AnnotFreeText,
		Rect:     PageRect{X: 40, Y: 120, W: 180, H: 40},
		Color:    RGBA{20, 20, 220, 255},
		FontSize: 16,
		Contents: "Sprite Hello World",
	}, nil); err != nil {
		t.Fatalf("AddAnnotation text: %v", err)
	}

	sz := doc.Pages[0]
	fullW, fullH := int(sz.Width), int(sz.Height)

	// 1. Check translucent rect sprite pixel values and transparency outside rect.
	rectKey := render.Key{Document: doc.ID, Page: 0, Size: image.Pt(fullW, fullH), Tile: image.Rect(20, 20, 160, 120)}
	layers, err := e.RenderAnnotDragLayers(ctx, doc, rectKey, "drag-rect", true)
	if err != nil {
		t.Fatalf("RenderAnnotDragLayers rect: %v", err)
	}
	if layers.Under == nil || layers.Sprite == nil {
		t.Fatalf("expected non-nil Under and Sprite: under=%v sprite=%v", layers.Under != nil, layers.Sprite != nil)
	}
	// Corner (2,2) is outside the rect (which starts at local (20,20)): must be fully transparent (A==0), proving page content was stripped.
	if c := layers.Sprite.NRGBAAt(2, 2); c.A != 0 {
		t.Fatalf("sprite outside annotation is not transparent: %+v", c)
	}
	// Center of rect at local (70, 50) must have translucent red fill with straight alpha (R > A).
	mid := layers.Sprite.NRGBAAt(70, 50)
	t.Logf("translucent rect sprite center pixel: %+v", mid)
	if mid.A < 100 || mid.A > 155 || mid.R < 190 {
		t.Fatalf("unexpected translucent rect sprite pixel (straight RGBA expected): %+v", mid)
	}

	// 2. Check FreeText sprite contains blue text pixels and excludes drag-rect and page content.
	textKey := render.Key{Document: doc.ID, Page: 0, Size: image.Pt(fullW, fullH), Tile: image.Rect(30, 110, 230, 170)}
	textLayers, err := e.RenderAnnotDragLayers(ctx, doc, textKey, "drag-text", true)
	if err != nil {
		t.Fatalf("RenderAnnotDragLayers text: %v", err)
	}
	if textLayers.Sprite == nil {
		t.Fatal("expected non-nil FreeText sprite")
	}
	blueCount := 0
	for y := 0; y < textLayers.Sprite.Bounds().Dy(); y++ {
		for x := 0; x < textLayers.Sprite.Bounds().Dx(); x++ {
			c := textLayers.Sprite.NRGBAAt(x, y)
			if c.A > 128 && c.B > 180 && c.R < 80 {
				blueCount++
			}
		}
	}
	t.Logf("FreeText sprite blue pixels: %d, corner=%+v", blueCount, textLayers.Sprite.NRGBAAt(1, 1))
	if blueCount < 50 {
		t.Fatalf("FreeText sprite missing rendered text pixels: count=%d", blueCount)
	}
	if c := textLayers.Sprite.NRGBAAt(1, 1); c.A != 0 {
		t.Fatalf("FreeText sprite corner not transparent: %+v", c)
	}
}

func TestAnnotModDateAndWrapBreaks(t *testing.T) {
	// 1. Verify /M PDF date format and persisted /M string on add/update.
	now := time.Date(2026, 12, 23, 14, 5, 9, 0, time.UTC)
	if got := formatPDFDate(now); got != "D:20261223140509Z00'00'" {
		t.Fatalf("formatPDFDate = %q", got)
	}
	e := loadTestEngine(t)
	ctx := t.Context()
	data := loadSamplePDF(t)
	doc, err := e.OpenBytes(ctx, 204, data, "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID:       "m-test",
		Subtype:  AnnotText,
		Rect:     PageRect{X: 20, Y: 20, W: 20, H: 20},
		Color:    RGBA{R: 255, G: 204, B: 0, A: 255},
		Contents: "note",
	}, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	mu.Lock()
	page, release := e.acquirePage(doc, 0)
	annot, idx := e.findAnnotByID(doc, page, 0, "m-test")
	var mVal string
	if idx >= 0 {
		mVal = e.annotString(annot, "M")
		e.closeAnnot(annot)
	}
	release(true)
	mu.Unlock()
	if !strings.HasPrefix(mVal, "D:") || !strings.HasSuffix(mVal, "Z00'00'") {
		t.Fatalf("expected ISO 32000-1 /M date on annotation, got %q", mVal)
	}

	// 2. Verify wrapParagraph handles exact CJK fit and Latin word boundaries cleanly.
	fixedWidth := func(s string) float32 { return float32(len([]rune(s))) * 10 }
	cjkLines := wrapParagraph("中文测试", 20, fixedWidth)
	if len(cjkLines) != 2 || cjkLines[0] != "中文" || cjkLines[1] != "测试" {
		t.Fatalf("wrapParagraph CJK = %#v, want [中文 测试]", cjkLines)
	}
	latinLines := wrapParagraph("hello world", 50, fixedWidth)
	if len(latinLines) != 2 || latinLines[0] != "hello" || latinLines[1] != "world" {
		t.Fatalf("wrapParagraph Latin = %#v, want [hello world]", latinLines)
	}
	mixed := []rune("hello 中文文本")
	if got := lastBreakIndex(mixed); got != len(mixed)-1 {
		t.Fatalf("expected CJK rightmost break %d for %q, got %d", len(mixed)-1, string(mixed), got)
	}
	latin := []rune("hello worl")
	if got := lastBreakIndex(latin); got != 5 {
		t.Fatalf("expected space break 5 for %q, got %d", string(latin), got)
	}
}
