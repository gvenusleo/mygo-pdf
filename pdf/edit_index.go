package pdf

import (
	"context"
	"slices"

	"github.com/gvenusleo/mygo-pdf/internal/layout"
)

func (e *Editor) storeAnnotCache(page int, list []Annotation) {
	e.annots[page] = list
	e.annotOrder = slices.DeleteFunc(e.annotOrder, func(p int) bool { return p == page })
	e.annotOrder = append(e.annotOrder, page)
	e.trimAnnotCaches()
}

func (e *Editor) trimAnnotCaches() {
	if len(e.annotOrder) <= maxCachedAnnotPages {
		return
	}
	first, last := e.v.visiblePages()
	for len(e.annotOrder) > maxCachedAnnotPages {
		evictIdx := slices.IndexFunc(e.annotOrder, func(p int) bool {
			return (p < first || p > last) && p != e.selectedPage && p != e.formFocusedPage
		})
		if evictIdx < 0 {
			return
		}
		p := e.annotOrder[evictIdx]
		e.annotOrder = slices.Delete(e.annotOrder, evictIdx, evictIdx+1)
		delete(e.annots, p)
		delete(e.annotReq, p)
		delete(e.formFields, p)
		delete(e.formReq, p)
	}
}

// applyStructuralEdit updates viewer layout and remaps untouched page caches
// when pages are inserted, deleted, reordered, rotated, or resized. It preserves
// incremental geometry for reader-backed documents with unmeasured pages.
func (v *Viewer) applyStructuralEdit(newPages []pageSize, oldToNew []int, dirtyPages []int) {
	// Cancel stale pending navigation, find, outline, and link focus before shrinking pages.
	v.pendingNavigation = nil
	v.clearFind()
	v.cancelOutlineRequest()
	v.focusedLink = semanticLinkKey{}

	anchor := v.centerAnchor()
	merged := mergePageSizes(v.layout.Geometry, newPages, oldToNew)
	if oldToNew != nil {
		v.remapCaches(len(merged), oldToNew)
		if anchor.Page >= 0 && anchor.Page < len(oldToNew) {
			if mapped := oldToNew[anchor.Page]; mapped >= 0 {
				anchor.Page = mapped
			} else {
				anchor.Page = min(anchor.Page, len(merged)-1)
				anchor.Fraction = 0
			}
		}
	}
	v.pages = merged
	if len(v.pageRev) != len(merged) {
		grown := make([]uint64, len(merged))
		copy(grown, v.pageRev)
		v.pageRev = grown
	}
	for _, p := range dirtyPages {
		if p >= 0 && p < len(v.pageRev) {
			v.pageRev[p]++
			delete(v.tilePreviews, p)
			v.evictPageErrors(p, true)
			// When page geometry changed in place (Rotate/Crop/ResetCrop), drop the
			// old-aspect whole-page bitmap so it never stretches into the new bounds.
			if oldToNew == nil {
				v.removePage(p)
				delete(v.dimensionErrors, p)
			}
		}
	}
	g := buildGeometryFromSizes(merged)
	v.layout = fitLayout(g, v.viewport())
	if v.docContext != nil {
		v.worker.startDimensions(loadPlan{layout: v.layout, keys: []rasterKey{{Document: v.document}}}, v.docContext)
	}
	v.restoreCenter(anchor)
	v.navigation = pageNavigation{}
	v.hasSelection, v.pointer = false, pointerDrag{}
	v.clearTiles()
	v.setRasterDemand(nil, -1, 0, nil)
	v.redraw()
}

func mergePageSizes(oldGeom layout.Geometry, newPages []pageSize, oldToNew []int) []pageSize {
	merged := slices.Clone(newPages)
	if oldToNew != nil {
		for oldIdx, newIdx := range oldToNew {
			if newIdx >= 0 && newIdx < len(merged) && merged[newIdx].Width <= 0 &&
				oldIdx < oldGeom.Count() && oldGeom.Exact(oldIdx) {
				merged[newIdx] = oldGeom.Size(oldIdx)
			}
		}
		return merged
	}
	for i := range merged {
		if merged[i].Width <= 0 && i < oldGeom.Count() && oldGeom.Exact(i) {
			merged[i] = oldGeom.Size(i)
		}
	}
	return merged
}

func buildGeometryFromSizes(sizes []pageSize) layout.Geometry {
	hasUnmeasured := false
	hasEstimate := false
	estimate := pageSize{Width: 595.28, Height: 841.89}
	for _, sz := range sizes {
		if sz.Width <= 0 || sz.Height <= 0 {
			hasUnmeasured = true
		} else if !hasEstimate {
			estimate = sz
			hasEstimate = true
		}
	}
	if !hasUnmeasured {
		return layout.NewGeometry(sizes)
	}
	g := layout.NewIncrementalGeometry(len(sizes), estimate)
	for i, sz := range sizes {
		if sz.Width > 0 && sz.Height > 0 {
			g.SetSize(i, sz)
		}
	}
	return g
}

func (v *Viewer) remapCaches(newCount int, oldToNew []int) {
	newRev := make([]uint64, newCount)
	newCache := make(map[int]cachedPage, len(v.cache))
	var newCacheSize int
	v.recency.Init()

	for oldIdx, newIdx := range oldToNew {
		if newIdx < 0 || newIdx >= newCount {
			continue
		}
		newRev[newIdx] = v.pageRevision(oldIdx)
		if entry, ok := v.cache[oldIdx]; ok && entry.frame != nil {
			entry.frame.key.Page = newIdx
			entry.recency = v.recency.PushFront(newIdx)
			newCache[newIdx] = entry
			newCacheSize += entry.frame.frameBytes()
		}
	}
	v.pageRev = newRev
	v.cache, v.cacheSize = newCache, newCacheSize
	// Drop cached link/text metadata on structural shifts so internal GoTo links re-resolve cleanly.
	v.resetMetadata()
	v.dimensionErrors = nil
}

// ensureVisibleAnnotations submits lazy, replaceable, lower-priority indexing
// requests for visible pages so fast scrolling on large PDFs never blocks rendering.
func (e *Editor) ensureVisibleAnnotations(first, last int) {
	if e.v.document == 0 || len(e.v.pages) == 0 || e.v.docContext == nil {
		return
	}
	var wanted []geometryKey
	for page := first; page <= last; page++ {
		rev := e.v.pageRevision(page)
		annotRev, hasAnnot := e.annotReq[page]
		formRev, hasForm := e.formReq[page]
		if !hasAnnot || annotRev != rev || !hasForm || formRev != rev {
			wanted = append(wanted, geometryKey{document: e.v.document, page: page, revision: rev})
		}
	}
	if !slices.Equal(wanted, e.annotWanted) {
		e.annotWanted = wanted
		e.v.worker.submitAnnotIndex(wanted)
	}
}

func (v *Viewer) readAnnotIndex(e *engine, doc *document, key geometryKey, ctx context.Context) {
	delivered := false
	if doc != nil && doc.ID == key.document && ctx.Err() == nil && v.editor != nil {
		rawAnnots, aErr := e.ListAnnotations(ctx, doc, key.page)
		rawForms, fErr := e.ListFormFields(ctx, doc, key.page)
		if ctx.Err() == nil && (aErr == nil || fErr == nil) {
			var annots []Annotation
			if aErr == nil {
				annots = convertAnnotations(rawAnnots)
			}
			var forms []FormField
			if fErr == nil {
				forms = convertFormFields(rawForms)
			}
			delivered = v.deliver(ctx, func() bool {
				if v.document != key.document || v.pageRevision(key.page) != key.revision || v.editor == nil {
					return false
				}
				ed := v.editor
				if aErr == nil {
					ed.storeAnnotCache(key.page, annots)
					ed.annotReq[key.page] = key.revision
				}
				if fErr == nil {
					ed.formFields[key.page] = forms
					ed.formReq[key.page] = key.revision
				}
				ed.annotWanted = slices.DeleteFunc(ed.annotWanted, func(w geometryKey) bool { return w == key })
				return true
			})
		}
	}
	w := v.worker
	w.mu.Lock()
	if w.cancelPage != nil {
		w.cancelPage()
		w.cancelPage = nil
	}
	w.inAnnotIndex = geometryKey{}
	if delivered {
		w.annotIndex = slices.DeleteFunc(w.annotIndex, func(wanted geometryKey) bool { return wanted == key })
	}
	w.mu.Unlock()
}

func (e *Editor) findAnnotPage(id AnnotationID) int {
	if id == "" {
		return -1
	}
	for _, ov := range e.pendingOverlays {
		if ov.annotID == id {
			return ov.page
		}
	}
	return e.findCachedAnnotPage(id)
}

// findAnnotOrPending returns the latest optimistic annotation from pendingOverlays
// when an edit/create is still in flight, falling back to the worker-populated cache.
func (e *Editor) findAnnotOrPending(id AnnotationID) (Annotation, bool) {
	if id == "" {
		return Annotation{}, false
	}
	for i := len(e.pendingOverlays) - 1; i >= 0; i-- {
		if ov := e.pendingOverlays[i]; ov.annotID == id {
			return ov.annot, true
		}
	}
	return e.findCachedAnnot(id)
}

func (e *Editor) findCachedAnnotPage(id AnnotationID) int {
	if id == "" {
		return -1
	}
	if e.selected == id && e.selectedPage >= 0 {
		if slices.ContainsFunc(e.annots[e.selectedPage], func(a Annotation) bool { return a.ID == id }) {
			return e.selectedPage
		}
	}
	for page, list := range e.annots {
		if slices.ContainsFunc(list, func(a Annotation) bool { return a.ID == id }) {
			return page
		}
	}
	return -1
}

func (e *Editor) findCachedAnnot(id AnnotationID) (Annotation, bool) {
	if id == "" {
		return Annotation{}, false
	}
	if e.selected == id && e.selectedPage >= 0 {
		if list := e.annots[e.selectedPage]; len(list) > 0 {
			if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == id }); i >= 0 {
				return list[i], true
			}
		}
	}
	for page, list := range e.annots {
		if i := slices.IndexFunc(list, func(a Annotation) bool { return a.ID == id }); i >= 0 {
			if e.selected == id {
				e.selectedPage = page
			}
			return list[i], true
		}
	}
	return Annotation{}, false
}
