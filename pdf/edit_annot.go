package pdf

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// ReadAnnotations reads all editable annotations on a 1-based page and invokes
// onResult on the window's UI thread.
func (e *Editor) ReadAnnotations(ctx context.Context, page int, onResult func([]Annotation, error)) uint64 {
	if onResult == nil {
		return 0
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return 0
	}
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return 0
	}
	e.nextReq++
	reqID, docID, rev := e.nextReq, e.v.document, e.v.pageRevision(idx)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			raw, err := eng.ListAnnotations(linked, doc, idx)
			var list []Annotation
			if err == nil {
				list = convertAnnotations(raw)
			}
			e.v.deliver(orig, func() bool {
				if e.v.document != docID {
					return false
				}
				if err == nil && e.v.pageRevision(idx) == rev {
					e.annots[idx] = slices.Clone(list)
					e.annotReq[idx] = rev
				}
				onResult(list, err)
				return true
			})
		},
	})
	return reqID
}

// AddAnnotation adds a new annotation to a 1-based page and records an undo step.
func (e *Editor) AddAnnotation(ctx context.Context, page int, spec AnnotationSpec) (AnnotationID, error) {
	idx, err := e.checkPage(page)
	if err != nil {
		return "", err
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	id := e.nextAnnotID()
	pdfSpec, ok := toPDFiumAnnotation(id, idx, spec)
	if !ok {
		return "", fmt.Errorf("unsupported annotation kind %d", spec.Kind)
	}
	docID, resolver := e.v.document, e.v.options.FontResolver
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		if err := eng.AddAnnotation(ctx, doc, idx, pdfSpec, resolver); err != nil {
			return editOutcome{}, historyOp{}, err
		}
		list, err := eng.ListAnnotations(ctx, doc, idx)
		if err != nil {
			return editOutcome{}, historyOp{}, err
		}
		empty := AnnotationID("")
		outcome := annotOutcome(idx, list, &empty)
		op := historyOp{
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				if err := eng.DeleteAnnotation(ctx, doc, idx, string(id)); err != nil {
					return editOutcome{}, err
				}
				after, err := eng.ListAnnotations(ctx, doc, idx)
				return annotOutcome(idx, after, &empty), err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				if err := eng.AddAnnotation(ctx, doc, idx, pdfSpec, resolver); err != nil {
					return editOutcome{}, err
				}
				after, err := eng.ListAnnotations(ctx, doc, idx)
				return annotOutcome(idx, after, &empty), err
			},
		}
		return outcome, op, nil
	})
	return id, nil
}

// UpdateAnnotation modifies an existing annotation on a 1-based page.
func (e *Editor) UpdateAnnotation(ctx context.Context, page int, id AnnotationID, patch AnnotationPatch) error {
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if id == "" {
		return ErrNotFound
	}
	docID, resolver := e.v.document, e.v.options.FontResolver
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runUpdateAnnotation(ctx, eng, doc, idx, id, patch, resolver)
	})
	return nil
}

func runUpdateAnnotation(ctx context.Context, eng *engine, doc *document, idx int, id AnnotationID, patch AnnotationPatch, resolver pdfium.FontResolver) (editOutcome, historyOp, error) {
	beforeList, err := eng.ListAnnotations(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	pos := slices.IndexFunc(beforeList, func(a pdfium.Annotation) bool { return a.ID == string(id) })
	if pos < 0 {
		return editOutcome{}, historyOp{}, fmt.Errorf("%w: annotation %q", ErrNotFound, id)
	}
	prev := beforeList[pos]
	next := applyAnnotPatch(prev, patch)
	var stashIDs []uint64
	keepStash := false
	if !isManagedAnnotID(prev.ID) {
		if stashIDs, err = eng.StashPages(ctx, doc, []int{idx}); err != nil {
			return editOutcome{}, historyOp{}, err
		}
		defer func() {
			if !keepStash {
				eng.DropStashedPages(doc, stashIDs)
			}
		}()
	}
	if err := eng.UpdateAnnotation(ctx, doc, idx, next, resolver); err != nil {
		return editOutcome{}, historyOp{}, err
	}
	afterList, err := eng.ListAnnotations(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash = true
	op := historyOp{
		stashIDs: stashIDs,
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if len(stashIDs) > 0 {
				if _, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, stashIDs, true); err != nil {
					return editOutcome{}, err
				}
			} else if err := eng.UpdateAnnotation(ctx, doc, idx, prev, resolver); err != nil {
				return editOutcome{}, err
			}
			after, err := eng.ListAnnotations(ctx, doc, idx)
			return annotOutcome(idx, after, nil), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.UpdateAnnotation(ctx, doc, idx, next, resolver); err != nil {
				return editOutcome{}, err
			}
			after, err := eng.ListAnnotations(ctx, doc, idx)
			return annotOutcome(idx, after, nil), err
		},
	}
	return annotOutcome(idx, afterList, nil), op, nil
}

// DeleteAnnotation removes an annotation from a 1-based page with lossless undo support.
func (e *Editor) DeleteAnnotation(ctx context.Context, page int, id AnnotationID) error {
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if id == "" {
		return ErrNotFound
	}
	docID, resolver := e.v.document, e.v.options.FontResolver
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runDeleteAnnotation(ctx, eng, doc, idx, id, resolver)
	})
	return nil
}

func runDeleteAnnotation(ctx context.Context, eng *engine, doc *document, idx int, id AnnotationID, resolver pdfium.FontResolver) (editOutcome, historyOp, error) {
	beforeList, err := eng.ListAnnotations(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	pos := slices.IndexFunc(beforeList, func(a pdfium.Annotation) bool { return a.ID == string(id) })
	if pos < 0 {
		return editOutcome{}, historyOp{}, fmt.Errorf("%w: annotation %q", ErrNotFound, id)
	}
	removed := beforeList[pos]
	var stashIDs []uint64
	keepStash := false
	if !isManagedAnnotID(removed.ID) {
		if stashIDs, err = eng.StashPages(ctx, doc, []int{idx}); err != nil {
			return editOutcome{}, historyOp{}, err
		}
		defer func() {
			if !keepStash {
				eng.DropStashedPages(doc, stashIDs)
			}
		}()
	}
	if err := eng.DeleteAnnotation(ctx, doc, idx, string(id)); err != nil {
		return editOutcome{}, historyOp{}, err
	}
	afterList, err := eng.ListAnnotations(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash = true
	empty := AnnotationID("")
	op := historyOp{
		stashIDs: stashIDs,
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if len(stashIDs) > 0 {
				if _, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, stashIDs, true); err != nil {
					return editOutcome{}, err
				}
			} else if err := eng.AddAnnotation(ctx, doc, idx, removed, resolver); err != nil {
				return editOutcome{}, err
			}
			after, err := eng.ListAnnotations(ctx, doc, idx)
			return annotOutcome(idx, after, &id), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.DeleteAnnotation(ctx, doc, idx, string(id)); err != nil {
				return editOutcome{}, err
			}
			after, err := eng.ListAnnotations(ctx, doc, idx)
			return annotOutcome(idx, after, &empty), err
		},
	}
	return annotOutcome(idx, afterList, &empty), op, nil
}

// DeleteSelected removes the currently selected annotation, if any.
func (e *Editor) DeleteSelected(ctx context.Context) error {
	if err := e.checkReady(); err != nil {
		return err
	}
	if e.selected == "" {
		return ErrNotFound
	}
	page := e.findCachedAnnotPage(e.selected)
	if page < 0 {
		return ErrNotFound
	}
	return e.DeleteAnnotation(ctx, page+1, e.selected)
}

// HighlightSelection converts the viewer's current text selection (including
// multi-page selections) into markup annotations as a single atomic undo step.
// A zero color (A == 0) uses the active tool style or semantic default color.
func (e *Editor) HighlightSelection(ctx context.Context, kind MarkupKind, color RGBA) (AnnotationID, error) {
	if err := e.checkReady(); err != nil {
		return "", err
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if !e.v.hasSelection {
		return "", ErrNotFound
	}
	annKind, tool := AnnotationHighlight, ToolHighlight
	switch kind {
	case MarkupUnderline:
		annKind, tool = AnnotationUnderline, ToolUnderline
	case MarkupStrikeout:
		annKind, tool = AnnotationStrikeout, ToolStrikeout
	}
	if color.A == 0 {
		color = e.effectiveColor(tool)
	}
	sel := e.v.selection
	pageCount := sel.Last.Page - sel.First.Page + 1
	ids := make([]AnnotationID, pageCount)
	cachedData := make(map[int]*geometry, pageCount)
	var firstID AnnotationID
	for i := range pageCount {
		p := sel.First.Page + i
		ids[i] = e.nextAnnotID()
		if m := e.v.metadata[p].data; m != nil {
			cachedData[p] = m
			if firstID == "" {
				if q := selectionQuadsFromGeometry(p, sel, m, fromRenderPageSize(e.v.layout.Geometry.Size(p))); len(q) > 0 {
					firstID = ids[i]
				}
			}
		} else if firstID == "" {
			firstID = ids[i]
		}
	}
	if firstID == "" {
		return "", ErrNotFound
	}
	docID, resolver := e.v.document, e.v.options.FontResolver
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runHighlightSelection(ctx, eng, doc, sel, ids, cachedData, annKind, color, resolver)
	})
	e.v.hasSelection = false
	e.v.redraw()
	return firstID, nil
}

type createdMarkup struct {
	page int
	id   AnnotationID
	spec pdfium.Annotation
}

func runHighlightSelection(ctx context.Context, eng *engine, doc *document, sel textRange, ids []AnnotationID, cached map[int]*geometry, kind AnnotationKind, color RGBA, resolver pdfium.FontResolver) (editOutcome, historyOp, error) {
	created, err := createSelectionMarkups(ctx, eng, doc, sel, ids, cached, kind, color, resolver)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	buildMulti := func(callCtx context.Context, selID *AnnotationID) (editOutcome, error) {
		out := editOutcome{annots: make(map[int][]Annotation, len(created)), selected: selID}
		for _, c := range created {
			list, err := eng.ListAnnotations(callCtx, doc, c.page)
			if err != nil {
				return editOutcome{}, err
			}
			out.dirtyPages = append(out.dirtyPages, c.page)
			out.annots[c.page] = convertAnnotations(list)
		}
		return out, nil
	}
	empty := AnnotationID("")
	outcome, err := buildMulti(ctx, &empty)
	if err != nil {
		rollbackCreatedMarkups(eng, doc, created)
		return editOutcome{}, historyOp{}, err
	}
	op := historyOp{
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			for _, c := range created {
				if err := eng.DeleteAnnotation(ctx, doc, c.page, string(c.id)); err != nil {
					return editOutcome{}, err
				}
			}
			return buildMulti(ctx, &empty)
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			for _, c := range created {
				if err := eng.AddAnnotation(ctx, doc, c.page, c.spec, resolver); err != nil {
					return editOutcome{}, err
				}
			}
			return buildMulti(ctx, &empty)
		},
	}
	return outcome, op, nil
}

func rollbackCreatedMarkups(eng *engine, doc *document, created []createdMarkup) {
	for _, c := range created {
		_ = eng.DeleteAnnotation(context.Background(), doc, c.page, string(c.id))
	}
}

func createSelectionMarkups(ctx context.Context, eng *engine, doc *document, sel textRange, ids []AnnotationID, cached map[int]*geometry, kind AnnotationKind, color RGBA, resolver pdfium.FontResolver) ([]createdMarkup, error) {
	var created []createdMarkup
	for i := range ids {
		p := sel.First.Page + i
		data := cached[p]
		if data == nil {
			var err error
			if data, err = eng.ReadGeometry(ctx, doc, p); err != nil {
				rollbackCreatedMarkups(eng, doc, created)
				return nil, err
			}
		}
		size := doc.Pages[p]
		if size.Width <= 0 || size.Height <= 0 {
			var err error
			if size, err = eng.ReadPageSize(ctx, doc, p, false); err != nil {
				rollbackCreatedMarkups(eng, doc, created)
				return nil, err
			}
		}
		quads := selectionQuadsFromGeometry(p, sel, data, fromRenderPageSize(size))
		if len(quads) == 0 {
			continue
		}
		pdfSpec, ok := toPDFiumAnnotation(ids[i], p, AnnotationSpec{Kind: kind, Color: color, Quads: quads})
		if !ok {
			continue
		}
		if err := eng.AddAnnotation(ctx, doc, p, pdfSpec, resolver); err != nil {
			rollbackCreatedMarkups(eng, doc, created)
			return nil, err
		}
		created = append(created, createdMarkup{page: p, id: ids[i], spec: pdfSpec})
	}
	if len(created) == 0 {
		return nil, ErrNotFound
	}
	return created, nil
}

func annotOutcome(page int, raw []pdfium.Annotation, sel *AnnotationID) editOutcome {
	return editOutcome{
		dirtyPages: []int{page},
		annots:     map[int][]Annotation{page: convertAnnotations(raw)},
		selected:   sel,
	}
}

func convertAnnotations(raw []pdfium.Annotation) []Annotation {
	out := make([]Annotation, len(raw))
	for i, a := range raw {
		out[i] = fromPDFiumAnnotation(a)
	}
	return out
}

func applyAnnotPatch(base pdfium.Annotation, patch AnnotationPatch) pdfium.Annotation {
	if patch.Rect != nil {
		base.Rect = toPDFiumRect(*patch.Rect)
	}
	if patch.Color != nil {
		base.Color = toPDFiumRGBA(*patch.Color)
	}
	if patch.FillColor != nil {
		base.Interior = toPDFiumRGBA(*patch.FillColor)
	}
	if patch.HasFill != nil {
		base.HasInterior = *patch.HasFill
	}
	if patch.StrokeWidth != nil {
		base.StrokeWidth = *patch.StrokeWidth
	}
	if patch.FontSize != nil {
		base.FontSize = *patch.FontSize
	}
	if patch.FontFamily != nil {
		base.FontFamily = *patch.FontFamily
	}
	if patch.Contents != nil {
		base.Contents = *patch.Contents
	}
	if patch.Strokes != nil {
		base.Strokes = toPDFiumStrokes(*patch.Strokes)
	}
	if patch.LineStart != nil {
		base.LineStart = toPDFiumPoint(*patch.LineStart)
		base.HasLine = true
	}
	if patch.LineEnd != nil {
		base.LineEnd = toPDFiumPoint(*patch.LineEnd)
		base.HasLine = true
	}
	return base
}

func isManagedAnnotID(id string) bool {
	return strings.HasPrefix(id, "mygo-")
}
