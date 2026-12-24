package pdfium

import (
	"bytes"
	"image"
	"math"
	"testing"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func TestPageOperationsRoundTrip(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	origCount := len(doc.Pages)
	if origCount < 2 {
		t.Fatalf("sample.pdf has %d pages, need at least 2", origCount)
	}

	// 1. Insert a distinct-sized blank page at index 1.
	sizes, err := e.InsertBlankPage(ctx, doc, 1, render.PageSize{Width: 300, Height: 500})
	if err != nil {
		t.Fatalf("InsertBlankPage: %v", err)
	}
	if len(sizes) != origCount+1 || math.Abs(float64(sizes[1].Width-300)) > 1 || math.Abs(float64(sizes[1].Height-500)) > 1 {
		t.Fatalf("unexpected sizes after InsertBlankPage: %+v", sizes)
	}

	// 2. Rotate page 1 by 90 degrees -> width and height swap.
	sizes, err = e.RotatePages(ctx, doc, []int{1}, 1)
	if err != nil {
		t.Fatalf("RotatePages: %v", err)
	}
	if math.Abs(float64(sizes[1].Width-500)) > 1 || math.Abs(float64(sizes[1].Height-300)) > 1 {
		t.Fatalf("rotated page size = %+v, want ~500x300", sizes[1])
	}

	// 3. Crop page 1 and then reset crop.
	prevCrop, sizes, err := e.CropPage(ctx, doc, 1, PageRect{X: 20, Y: 10, W: 200, H: 150})
	if err != nil {
		t.Fatalf("CropPage: %v", err)
	}
	if math.Abs(float64(sizes[1].Width-200)) > 1 || math.Abs(float64(sizes[1].Height-150)) > 1 {
		t.Fatalf("cropped size = %+v, want ~200x150", sizes[1])
	}
	sizes, err = e.RestoreCropStates(ctx, doc, []PageCropState{prevCrop})
	if err != nil {
		t.Fatalf("RestoreCropStates: %v", err)
	}
	if math.Abs(float64(sizes[1].Width-500)) > 1 || math.Abs(float64(sizes[1].Height-300)) > 1 {
		t.Fatalf("restored size = %+v, want ~500x300", sizes[1])
	}

	// 4. Move page 1 to index 0 and verify oldToNew + page sizes.
	oldToNew, sizes, err := e.MovePages(ctx, doc, []int{1}, 0)
	if err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	if oldToNew[1] != 0 || oldToNew[0] != 1 {
		t.Fatalf("oldToNew = %v, want [1 0 ...]", oldToNew)
	}
	if math.Abs(float64(sizes[0].Width-500)) > 1 {
		t.Fatalf("moved page 0 size = %+v, want ~500x300", sizes[0])
	}

	// 5. Import page 0 from sample.pdf at the end.
	added, sizes, err := e.ImportPages(ctx, doc, loadSamplePDF(t), "", []int{0}, len(doc.Pages))
	if err != nil || added != 1 {
		t.Fatalf("ImportPages: added=%d err=%v", added, err)
	}
	if len(sizes) != origCount+2 {
		t.Fatalf("page count after import = %d, want %d", len(sizes), origCount+2)
	}

	// 6. Export pages [0, last] into a new PDF without mutating doc.
	var exported bytes.Buffer
	if err := e.ExportPages(ctx, doc, &exported, []int{0, len(doc.Pages) - 1}, SaveOptions{}); err != nil {
		t.Fatalf("ExportPages: %v", err)
	}
	expDoc, err := e.OpenBytes(ctx, 2, exported.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen exported PDF: %v", err)
	}
	if len(expDoc.Pages) != 2 || math.Abs(float64(expDoc.Pages[0].Width-500)) > 1 {
		e.Close(expDoc)
		t.Fatalf("exported doc pages = %+v, want 2 pages starting with 500x300", expDoc.Pages)
	}
	e.Close(expDoc)

	// 7. Delete page 0, save doc, and reopen to verify persistence.
	sizes, err = e.DeletePages(ctx, doc, []int{0})
	if err != nil {
		t.Fatalf("DeletePages: %v", err)
	}
	if len(sizes) != origCount+1 {
		t.Fatalf("page count after delete = %d, want %d", len(sizes), origCount+1)
	}
	var saved bytes.Buffer
	if err := e.Save(ctx, doc, &saved, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened, err := e.OpenBytes(ctx, 3, saved.Bytes(), "")
	if err != nil {
		t.Fatalf("reopen saved: %v", err)
	}
	defer e.Close(reopened)
	if len(reopened.Pages) != origCount+1 {
		t.Fatalf("reopened page count = %d, want %d", len(reopened.Pages), origCount+1)
	}
}

func TestFlattenPageBakesAnnotationIntoContent(t *testing.T) {
	e := loadTestEngine(t)
	ctx := t.Context()
	doc, err := e.OpenBytes(ctx, 1, loadSamplePDF(t), "")
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer e.Close(doc)

	key := render.Key{Document: 1, Page: 0, Size: image.Pt(250, 350)}
	before, err := e.Render(ctx, doc, key, false)
	if err != nil {
		t.Fatalf("Render before: %v", err)
	}
	if err := e.AddAnnotation(ctx, doc, 0, Annotation{
		ID: "flat-rect", Subtype: AnnotSquare,
		Rect:  PageRect{X: 40, Y: 40, W: 160, H: 120},
		Color: RGBA{220, 20, 20, 255}, Interior: RGBA{255, 100, 100, 255}, HasInterior: true,
		StrokeWidth: 3,
	}, nil); err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	changed, err := e.FlattenPage(ctx, doc, 0, false)
	if err != nil || !changed {
		t.Fatalf("FlattenPage: changed=%v err=%v", changed, err)
	}
	annots, err := e.ListAnnotations(ctx, doc, 0)
	if err != nil {
		t.Fatalf("ListAnnotations: %v", err)
	}
	for _, a := range annots {
		if a.ID == "flat-rect" {
			t.Fatal("annotation still present after FlattenPage")
		}
	}
	after, err := e.Render(ctx, doc, render.Key{Document: 1, Page: 0, Revision: 1, Size: image.Pt(250, 350)}, false)
	if err != nil {
		t.Fatalf("Render after flatten: %v", err)
	}
	if bytes.Equal(before.Pix, after.Pix) {
		t.Fatal("flattened annotation is not visible in page content")
	}
}
