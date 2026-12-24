package pdf

import (
	"slices"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func (l pageLayout) rasterKey(document uint64, page int, resolution render.PageResolution) rasterKey {
	rect := l.Page(page)
	return rasterKey{Document: document, Page: page, Rotation: l.Rotation, Size: resolution.Size(rect.W, rect.H)}
}

func (v *Viewer) pageRevision(page int) uint64 {
	if page < 0 || page >= len(v.pageRev) {
		return 0
	}
	return v.pageRev[page]
}

func (v *Viewer) pageRasterKey(l pageLayout, page int, resolution render.PageResolution) rasterKey {
	key := l.rasterKey(v.document, page, resolution)
	key.Revision = v.pageRevision(page)
	return key
}

type pageRasterDemand struct {
	budget  int
	tileAll bool
	preview pageLayout
}

func (v *Viewer) pageRasterDemand(first, last int) pageRasterDemand {
	budget := render.VisibleBitmapBudget / (last - first + 1)
	if v.zoomGesture.active() {
		// Separate preview dimensions from the live zoom so a missing page
		// can finish rendering while successive gesture events arrive.
		vp := v.viewport()
		vp.Zoom = 1
		return pageRasterDemand{budget: budget, preview: fitLayout(v.layout.Geometry, vp)}
	}
	resolution := render.FullPageResolution(v.scale)
	var fullBytes int
	for i := first; i <= last; i++ {
		rect := v.layout.Page(i)
		size := resolution.Size(rect.W, rect.H)
		fullBytes += size.X * size.Y * 4
	}
	return pageRasterDemand{budget: budget, tileAll: fullBytes > render.VisibleBitmapBudget}
}

func (v *Viewer) visiblePageRaster(page int, demand pageRasterDemand) rasterKey {
	if demand.preview.Scale != 0 {
		return v.pageRasterKey(demand.preview, page, render.FallbackResolution(1, demand.budget))
	}
	key := v.pageRasterKey(v.layout, page, render.FullPageResolution(v.scale))
	if !demand.tileAll && !v.needsTiles(page, key) {
		return key
	}
	if frame := v.cache[page].frame; frame != nil && frame.key.Document == v.document &&
		frame.key.Revision == v.pageRevision(page) && frame.key.Rotation == v.rotation && frame.frameBytes() <= demand.budget {
		return frame.key
	}
	return v.pageRasterKey(v.layout, page, render.FallbackResolution(v.zoom, demand.budget))
}

func (v *Viewer) pageRasterError(page int, demand pageRasterDemand) error {
	if err := v.dimensionErrors[page]; err != nil {
		return err
	}
	entry := v.cache[page]
	if entry.err != nil && entry.failed == v.visiblePageRaster(page, demand) {
		return entry.err
	}
	return nil
}

func (v *Viewer) requestVisible(first, last int) pageRasterDemand {
	if v.scrollY != v.lastScrollY {
		v.scrollingUp = v.scrollY < v.lastScrollY
		v.lastScrollY = v.scrollY
	}
	next := v.prefetchPage(first, last)
	v.requestDimensions(first, last, next)
	demand := v.pageRasterDemand(first, last)
	var requests, refinements []rasterKey
	for i := first; i <= last; i++ {
		if !v.layout.Geometry.Exact(i) {
			continue
		}
		if v.cache[i].frame == nil {
			requests = v.requestPage(requests, v.visiblePageRaster(i, demand))
		} else if demand.preview.Scale == 0 {
			refinements = v.requestPage(refinements, v.visiblePageRaster(i, demand))
		}
	}
	missing := len(requests)
	if demand.preview.Scale == 0 {
		requests = append(requests, v.requestTiles(first, last, demand.tileAll)...)
		requests = append(requests, refinements...)
		if next >= 0 && next < len(v.pages) && v.layout.Geometry.Exact(next) && v.cache[next].frame == nil {
			requests = v.requestPage(requests, v.pageRasterKey(v.layout, next, render.PreviewResolution(v.zoom)))
		}
	} else if missing == 0 {
		if mid, ok := v.midGesturePreview(first, last, demand); ok {
			requests = append(requests, mid)
		}
	}
	v.setRasterDemand(requests, next, missing, v.metadataRequests(first, last))
	return demand
}

func (v *Viewer) midGesturePreview(first, last int, demand pageRasterDemand) (rasterKey, bool) {
	if v.ctx == nil || !v.zoomGesture.active() {
		return rasterKey{}, false
	}
	if mid := v.zoomGesture.midPreview; mid.Document != 0 {
		entry := v.cache[mid.Page]
		if mid.Document != v.document || mid.Revision != v.pageRevision(mid.Page) || mid.Rotation != v.rotation || mid.Page < first || mid.Page > last ||
			mid.Size.X*mid.Size.Y*4 > demand.budget ||
			(entry.frame != nil && entry.frame.key == mid) || entry.failed == mid {
			v.zoomGesture.midPreview = rasterKey{}
		} else {
			return mid, true
		}
	}
	now := v.ctx.Now()
	if v.zoomGesture.lastPreviewAt.IsZero() || now.Sub(v.zoomGesture.lastPreviewAt) < zoomMidPreviewInterval {
		return rasterKey{}, false
	}
	res := render.FullPageResolution(v.scale)
	for i := first; i <= last; i++ {
		if !v.layout.Geometry.Exact(i) {
			continue
		}
		entry := v.cache[i]
		if entry.frame == nil {
			continue
		}
		target := v.pageRasterKey(v.layout, i, res)
		if target.Size.X*target.Size.Y*4 > demand.budget || entry.failed == target {
			continue
		}
		cur := entry.frame.key.Size
		// A partial tile grid still needs a whole-page preview to fill its gaps.
		if prev := v.tilePreviews[i]; len(prev) > 0 && prev[0].Document == v.document && prev[0].Rotation == v.rotation &&
			v.tileGridCoversViewport(v.layout.page(i), prev[0].Size, prev) {
			cur.X = max(cur.X, prev[0].Size.X)
			cur.Y = max(cur.Y, prev[0].Size.Y)
		}
		if float64(target.Size.X) >= float64(cur.X)*zoomMidPreviewMinRatio ||
			float64(target.Size.Y) >= float64(cur.Y)*zoomMidPreviewMinRatio {
			v.zoomGesture.midPreview = target
			v.zoomGesture.lastPreviewAt = now
			return target, true
		}
	}
	return rasterKey{}, false
}

func (v *Viewer) prefetchPage(first, last int) int {
	if v.scrollingUp {
		return first - 1
	}
	return last + 1
}

func (v *Viewer) requestPage(keys []rasterKey, key rasterKey) []rasterKey {
	entry := v.cache[key.Page]
	if entry.frame != nil {
		v.recency.MoveToFront(entry.recency)
		if entry.frame.key == key {
			return keys
		}
	}
	if entry.failed == key {
		return keys
	}
	return append(keys, key)
}

func (v *Viewer) setRasterDemand(keys []rasterKey, prefetchPage, missing int, metadata []geometryKey) {
	var prefetch rasterKey
	if len(keys) > 0 && keys[len(keys)-1].Page == prefetchPage {
		prefetch = keys[len(keys)-1]
	}
	if !slices.Equal(keys, v.wanted) || v.prefetch != prefetch ||
		v.missingBitmaps != missing || !slices.Equal(metadata, v.metadataWanted) {
		v.wanted, v.prefetch, v.missingBitmaps, v.metadataWanted = keys, prefetch, missing, metadata
		v.worker.submitPages(keys, prefetch, missing, metadata)
	}
}
