package pdf

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// TextInsertSpec describes static text to insert into a 1-based page's content stream.
type TextInsertSpec struct {
	Position   PagePoint
	Text       string
	FontSize   float32
	FontFamily string
	Color      RGBA
	LineHeight float32
}

// ImageInsertSpec describes an image (or transparent handwritten signature) to
// insert into a 1-based page's content stream. Provide either Image or Data (PNG/JPEG).
type ImageInsertSpec struct {
	Rect  PageRect
	Image image.Image
	Data  []byte
}

// InsertText inserts text into a 1-based page's content stream with lossless undo support.
func (e *Editor) InsertText(ctx context.Context, page int, spec TextInsertSpec) error {
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if spec.Text == "" {
		return nil
	}
	pdfSpec := pdfium.TextInsertSpec{
		Position:   toPDFiumPoint(spec.Position),
		Text:       spec.Text,
		FontSize:   spec.FontSize,
		FontFamily: spec.FontFamily,
		Color:      toPDFiumRGBA(spec.Color),
		LineHeight: spec.LineHeight,
	}
	resolver := e.v.options.FontResolver
	e.submitStashedPageOp(ctx, idx, func(ctx context.Context, eng *engine, doc *document) error {
		return eng.InsertText(ctx, doc, idx, pdfSpec, resolver)
	})
	return nil
}

// InsertImage embeds an image (or PNG/JPEG bytes) into a 1-based page's content stream
// with lossless undo support. Alpha transparency is preserved for PNG/NRGBA images.
func (e *Editor) InsertImage(ctx context.Context, page int, spec ImageInsertSpec) error {
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if spec.Rect.W <= 0 || spec.Rect.H <= 0 {
		return fmt.Errorf("image destination rectangle must have positive size")
	}
	if spec.Image == nil && len(spec.Data) == 0 {
		return fmt.Errorf("image or encoded image data is required")
	}
	rect := toPDFiumRect(spec.Rect)
	img := spec.Image
	dataCopy := bytes.Clone(spec.Data)
	e.submitStashedPageOp(ctx, idx, func(ctx context.Context, eng *engine, doc *document) error {
		if img == nil {
			decoded, _, err := image.Decode(bytes.NewReader(dataCopy))
			if err != nil {
				return fmt.Errorf("decode inserted image: %w", err)
			}
			img = decoded
		}
		return eng.InsertImage(ctx, doc, idx, pdfium.ImageInsertSpec{Rect: rect, Image: img})
	})
	return nil
}

func (e *Editor) submitStashedPageOp(ctx context.Context, idx int, apply func(context.Context, *engine, *document) error) {
	e.submitMutation(ctx, e.v.document, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		stashIDs, err := eng.StashPages(ctx, doc, []int{idx})
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		if err := apply(ctx, eng, doc); err != nil {
			eng.DropStashedPages(doc, stashIDs)
			return editOutcome{}, historyOp{}, err
		}
		op := historyOp{
			stashIDs: stashIDs,
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				_, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, stashIDs, true)
				return editOutcome{dirtyPages: []int{idx}}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				return editOutcome{dirtyPages: []int{idx}}, apply(ctx, eng, doc)
			},
		}
		return editOutcome{dirtyPages: []int{idx}}, op, nil
	})
}
