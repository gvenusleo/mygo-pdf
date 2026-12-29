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
// insert into a 1-based page's content stream or stage for [Editor.SetPendingImage].
// Provide either Image or Data (PNG/JPEG).
type ImageInsertSpec struct {
	Rect  PageRect
	Image image.Image
	Data  []byte
}

// InsertText inserts text into a 1-based page's content stream with lossless undo support.
func (e *Editor) InsertText(ctx context.Context, page int, spec TextInsertSpec) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireModify(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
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
// with lossless undo support. Alpha transparency is preserved for PNG/NRGBA images,
// and raw JPEG bytes are embedded directly without re-encoding.
func (e *Editor) InsertImage(ctx context.Context, page int, spec ImageInsertSpec) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireModify(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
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
			// Embed raw JPEG bytes directly without decoding/re-encoding as raw pixels.
			if len(dataCopy) >= 3 && dataCopy[0] == 0xff && dataCopy[1] == 0xd8 && dataCopy[2] == 0xff {
				return eng.InsertImage(ctx, doc, idx, pdfium.ImageInsertSpec{Rect: rect, Data: dataCopy})
			}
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
		preIDs, err := eng.StashPages(ctx, doc, []int{idx})
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		if err := apply(ctx, eng, doc); err != nil {
			eng.DropStashedPages(doc, preIDs)
			return editOutcome{}, historyOp{}, err
		}
		// Snapshot the post-edit page for Redo so large image/data buffers can be GC'd.
		postIDs, postErr := eng.StashPages(ctx, doc, []int{idx})
		allStash := append([]uint64(nil), preIDs...)
		if postErr == nil {
			allStash = append(allStash, postIDs...)
		}
		var fallbackApply func(context.Context, *engine, *document) error
		if postErr != nil {
			fallbackApply = apply
		}
		op := historyOp{
			stashIDs: allStash,
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				_, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, preIDs, true)
				return editOutcome{dirtyPages: []int{idx}, invalidateText: true}, err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				if len(postIDs) > 0 {
					_, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, postIDs, true)
					return editOutcome{dirtyPages: []int{idx}, invalidateText: true}, err
				}
				return editOutcome{dirtyPages: []int{idx}, invalidateText: true}, fallbackApply(ctx, eng, doc)
			},
		}
		return editOutcome{dirtyPages: []int{idx}, invalidateText: true}, op, nil
	})
}
