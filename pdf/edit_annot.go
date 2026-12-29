package pdf

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// ReadAnnotations reads all editable annotations on a 1-based page and invokes
// onResult on the window's UI thread. Once a non-zero request ID is returned,
// onResult is guaranteed to be called (with an error on cancellation, document
// switch, or viewer closure).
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
	var doneOnce sync.Once
	finish := func(list []Annotation, err error) {
		doneOnce.Do(func() {
			cleanup()
			e.v.publish(func() {
				if err == nil && e.v.document == docID && !e.v.closed && e.v.pageRevision(idx) == rev {
					e.storeAnnotCache(idx, slices.Clone(list))
					e.annotReq[idx] = rev
				}
				onResult(list, err)
			})
		})
	}
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: func() {
			if err := orig.Err(); err != nil {
				finish(nil, err)
			} else {
				finish(nil, ErrNotEditable)
			}
		},
		run: func(eng *engine, doc *document) {
			if err := linked.Err(); err != nil {
				if origErr := orig.Err(); origErr != nil {
					finish(nil, origErr)
				} else {
					finish(nil, ErrNotEditable)
				}
				return
			}
			if doc == nil || doc.ID != docID {
				finish(nil, ErrNotEditable)
				return
			}
			raw, err := eng.ListAnnotations(linked, doc, idx)
			var list []Annotation
			if err == nil {
				list = convertAnnotations(raw)
			}
			finish(list, err)
		},
	})
	return reqID
}

// AddAnnotation adds a new annotation to a 1-based page and records an undo step.
func (e *Editor) AddAnnotation(ctx context.Context, page int, spec AnnotationSpec) (AnnotationID, error) {
	if err := e.beginMutation(ctx); err != nil {
		return "", err
	}
	if err := e.requireAnnotate(); err != nil {
		return "", err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return "", err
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
		// Stash image annotations for redo so raw image buffers don't stay pinned in history.
		var redoStash []uint64
		if pdfSpec.IsImage {
			if ids, sErr := eng.StashPages(ctx, doc, []int{idx}); sErr == nil {
				redoStash = ids
				pdfSpec.Image = nil
				pdfSpec.ImageData = nil
			}
		}
		empty := AnnotationID("")
		outcome := annotOutcome(idx, list, nil)
		op := historyOp{
			stashIDs: redoStash,
			undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				if err := eng.DeleteAnnotation(ctx, doc, idx, string(id)); err != nil {
					return editOutcome{}, err
				}
				after, err := eng.ListAnnotations(ctx, doc, idx)
				return annotOutcome(idx, after, &empty), err
			},
			redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
				if len(redoStash) > 0 {
					if _, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, redoStash, true); err != nil {
						return editOutcome{}, err
					}
				} else if err := eng.AddAnnotation(ctx, doc, idx, pdfSpec, resolver); err != nil {
					return editOutcome{}, err
				}
				after, err := eng.ListAnnotations(ctx, doc, idx)
				return annotOutcome(idx, after, nil), err
			},
		}
		return outcome, op, nil
	})
	return id, nil
}

// UpdateAnnotation modifies an existing annotation on a 1-based page.
func (e *Editor) UpdateAnnotation(ctx context.Context, page int, id AnnotationID, patch AnnotationPatch) error {
	return e.updateAnnotationWithKey(ctx, page, id, patch, "")
}

func (e *Editor) updateAnnotationWithKey(ctx context.Context, page int, id AnnotationID, patch AnnotationPatch, coalesceKey string) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAnnotate(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if id == "" {
		return ErrNotFound
	}
	// Deep-clone all pointer fields on the UI thread before handing off to the worker.
	patchCopy := clonePatch(patch)
	docID, resolver := e.v.document, e.v.options.FontResolver
	e.submitMutation(ctx, docID, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runUpdateAnnotation(ctx, eng, doc, idx, id, patchCopy, resolver, coalesceKey)
	})
	return nil
}

func runUpdateAnnotation(ctx context.Context, eng *engine, doc *document, idx int, id AnnotationID, patch AnnotationPatch, resolver pdfium.FontResolver, coalesceKey string) (editOutcome, historyOp, error) {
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
	if annotationsEqual(prev, next) {
		return editOutcome{
			noOp:      true,
			noOpPage:  idx,
			noOpAnnot: id,
			annots:    map[int][]Annotation{idx: convertAnnotations(beforeList)},
		}, historyOp{}, nil
	}
	var stashIDs []uint64
	keepStash := false
	if needsUpdateStash(prev) {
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
		coalesceKey: coalesceKey,
		stashIDs:    stashIDs,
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

// needsUpdateStash reports whether updating prev requires backing up its whole
// page for lossless undo. Third-party native Line and non-image Stamp annotations
// keep their /AP streams intact across updates, so restoring prev directly is lossless.
func needsUpdateStash(prev pdfium.Annotation) bool {
	if isManagedAnnotID(prev.ID) {
		return false
	}
	if prev.Subtype == pdfium.AnnotLine {
		return false
	}
	if prev.Subtype == pdfium.AnnotStamp && !prev.IsImage {
		return false
	}
	return true
}

// DeleteAnnotation removes an annotation from a 1-based page with lossless undo support.
func (e *Editor) DeleteAnnotation(ctx context.Context, page int, id AnnotationID) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAnnotate(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if id == "" {
		return ErrNotFound
	}
	e.removePendingOverlay(idx, id)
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
	// Stash pre-existing annotations and image stamps whose pixel streams cannot be reconstructed from metadata alone.
	if !isManagedAnnotID(removed.ID) || removed.IsImage {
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
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireAnnotate(); err != nil {
		return err
	}
	if e.selected == "" {
		return ErrNotFound
	}
	page := e.findAnnotPage(e.selected)
	if page < 0 {
		return ErrNotFound
	}
	return e.DeleteAnnotation(ctx, page+1, e.selected)
}

// DuplicateSelected duplicates the currently selected vector or text annotation
// on the same page with a slight offset and selects the new copy.
func (e *Editor) DuplicateSelected(ctx context.Context) (AnnotationID, error) {
	if err := e.beginMutation(ctx); err != nil {
		return "", err
	}
	if err := e.requireAnnotate(); err != nil {
		return "", err
	}
	src, ok := e.SelectedAnnotation()
	if !ok || src.Page <= 0 {
		return "", ErrNotFound
	}
	if isTextMarkupKind(src.Kind) || src.Kind == AnnotationImage || src.Kind == AnnotationUnknown {
		return "", fmt.Errorf("%w: cannot duplicate annotation kind %d", ErrUnsupported, src.Kind)
	}
	page := src.Page - 1
	spec := duplicatedAnnotSpec(src, e.v.layout.Geometry.Size(page))
	id, err := e.AddAnnotation(ctx, src.Page, spec)
	if err != nil {
		return "", err
	}
	e.armPendingCreate(page, id, spec)
	e.setSelected(id, page)
	e.overlayRev++
	e.v.redraw()
	return id, nil
}

func duplicatedAnnotSpec(src Annotation, pageSize pageSize) AnnotationSpec {
	r := clampRectToPage(pageSize, PageRect{
		X: src.Rect.X + 16, Y: src.Rect.Y + 16, W: src.Rect.W, H: src.Rect.H,
	})
	dx, dy := r.X-src.Rect.X, r.Y-src.Rect.Y
	spec := AnnotationSpec{
		Kind:        src.Kind,
		Rect:        r,
		Color:       src.Color,
		FillColor:   src.FillColor,
		HasFill:     src.HasFill,
		StrokeWidth: src.StrokeWidth,
		FontSize:    src.FontSize,
		FontFamily:  src.FontFamily,
		Contents:    src.Contents,
	}
	if src.Kind == AnnotationArrow || src.Kind == AnnotationLine {
		spec.LineStart = PagePoint{X: src.LineStart.X + dx, Y: src.LineStart.Y + dy}
		spec.LineEnd = PagePoint{X: src.LineEnd.X + dx, Y: src.LineEnd.Y + dy}
	} else if src.Kind == AnnotationInk && len(src.Strokes) > 0 {
		spec.Strokes = translateStrokes(src.Strokes, dx, dy)
	}
	return spec
}

// HighlightSelection converts the viewer's current text selection (including
// multi-page selections) into markup annotations as a single atomic undo step.
// A zero color (A == 0) uses the active tool style or semantic default color.
func (e *Editor) HighlightSelection(ctx context.Context, kind MarkupKind, color RGBA) (AnnotationID, error) {
	if err := e.beginMutation(ctx); err != nil {
		return "", err
	}
	if err := e.requireAnnotate(); err != nil {
		return "", err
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
	for i := range pageCount {
		p := sel.First.Page + i
		if m := cachedData[p]; m != nil {
			if q := selectionQuadsFromGeometry(p, sel, m, fromRenderPageSize(e.v.layout.Geometry.Size(p))); len(q) > 0 {
				e.armPendingCreate(p, ids[i], AnnotationSpec{Kind: annKind, Color: color, Quads: q})
			}
		}
	}
	e.v.hasSelection = false
	e.overlayRev++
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
			var removed []createdMarkup
			for _, c := range created {
				if err := eng.DeleteAnnotation(ctx, doc, c.page, string(c.id)); err != nil {
					for _, r := range removed {
						_ = eng.AddAnnotation(context.Background(), doc, r.page, r.spec, resolver)
					}
					return editOutcome{}, err
				}
				removed = append(removed, c)
			}
			return buildMulti(ctx, &empty)
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			var added []createdMarkup
			for _, c := range created {
				if err := eng.AddAnnotation(ctx, doc, c.page, c.spec, resolver); err != nil {
					rollbackCreatedMarkups(eng, doc, added)
					return editOutcome{}, err
				}
				added = append(added, c)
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
	geomChanged := false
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
		w := *patch.StrokeWidth
		if !nearlyEqual(base.StrokeWidth, w) {
			geomChanged = true
		}
		base.StrokeWidth = w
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
		nextStrokes := toPDFiumStrokes(*patch.Strokes)
		if !strokesEqual(base.Strokes, nextStrokes) {
			geomChanged = true
		}
		base.Strokes = nextStrokes
	}
	if patch.LineStart != nil {
		pt := toPDFiumPoint(*patch.LineStart)
		if !pointNearlyEqual(base.LineStart, pt) {
			geomChanged = true
		}
		base.LineStart = pt
		base.HasLine = true
	}
	if patch.LineEnd != nil {
		pt := toPDFiumPoint(*patch.LineEnd)
		if !pointNearlyEqual(base.LineEnd, pt) {
			geomChanged = true
		}
		base.LineEnd = pt
		base.HasLine = true
	}
	// Recompute bounding Rect when line/arrow/ink geometry or stroke width changes
	// without an explicit Rect so thicker strokes or larger arrowheads are never clipped.
	if patch.Rect == nil && geomChanged {
		if base.HasLine || base.Subtype == pdfium.AnnotInk {
			base.Rect = pdfium.PageRect{}
		}
	}
	return base
}

func annotationsEqual(a, b pdfium.Annotation) bool {
	if a.Subtype != b.Subtype || a.Color != b.Color || a.Interior != b.Interior ||
		a.HasInterior != b.HasInterior || a.HasLine != b.HasLine ||
		a.Arrow != b.Arrow || a.IsImage != b.IsImage ||
		a.FontFamily != b.FontFamily || a.Contents != b.Contents {
		return false
	}
	if !nearlyEqual(a.StrokeWidth, b.StrokeWidth) || !nearlyEqual(a.FontSize, b.FontSize) {
		return false
	}
	if !rectNearlyEqual(a.Rect, b.Rect) {
		return false
	}
	if a.HasLine && (!pointNearlyEqual(a.LineStart, b.LineStart) || !pointNearlyEqual(a.LineEnd, b.LineEnd)) {
		return false
	}
	if !slices.Equal(a.Quads, b.Quads) || !strokesEqual(a.Strokes, b.Strokes) {
		return false
	}
	return b.Image == nil && len(b.ImageData) == 0
}

func nearlyEqual(a, b float32) bool {
	d := a - b
	return d > -0.01 && d < 0.01
}

func pointNearlyEqual(a, b pdfium.PagePoint) bool {
	return nearlyEqual(a.X, b.X) && nearlyEqual(a.Y, b.Y)
}

func rectNearlyEqual(a, b pdfium.PageRect) bool {
	return nearlyEqual(a.X, b.X) && nearlyEqual(a.Y, b.Y) &&
		nearlyEqual(a.W, b.W) && nearlyEqual(a.H, b.H)
}

func strokesEqual(a, b [][]pdfium.PagePoint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !slices.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func isManagedAnnotID(id string) bool {
	return strings.HasPrefix(id, "mygo-")
}
