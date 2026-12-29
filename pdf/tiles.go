package pdf

import (
	"cmp"
	"image"
	"math"
	"slices"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func (v *Viewer) tileBudget() int {
	return render.TileCacheBudget(v.width, v.height, v.scale)
}

func (v *Viewer) requestTiles(first, last int, all bool) []rasterKey {
	v.tileKeys = v.visibleTiles(first, last, all)
	for key, entry := range v.tiles {
		if slices.Contains(v.tileKeys, key) {
			continue
		}
		distance := v.tileDistance(key)
		if entry.frame == nil || distance > tileSide {
			v.removeTile(key)
		}
	}
	v.trimTiles()
	var requests []rasterKey
	for _, key := range v.tileKeys {
		entry := v.tiles[key]
		if entry.failed != key && entry.frame == nil {
			requests = append(requests, key)
		}
	}
	if v.zoomGesture.settled {
		if len(requests) == 0 {
			v.zoomGesture = zoomGesture{}
		} else {
			slices.SortStableFunc(requests, func(a, b rasterKey) int {
				return cmp.Compare(v.tileDistanceFromZoomAnchor(a), v.tileDistanceFromZoomAnchor(b))
			})
		}
	}
	return requests
}

func (v *Viewer) tileDistanceFromZoomAnchor(key rasterKey) float64 {
	page := v.layout.page(key.Page)
	w, h := float64(page.W)/float64(key.Size.X), float64(page.H)/float64(key.Size.Y)
	x := float64(v.scrollX + v.zoomGesture.x - page.X)
	y := float64(v.scrollY + v.zoomGesture.y - page.Y)
	dx := max(0, float64(key.Tile.Min.X)*w-x, x-float64(key.Tile.Max.X)*w)
	dy := max(0, float64(key.Tile.Min.Y)*h-y, y-float64(key.Tile.Max.Y)*h)
	return dx*dx + dy*dy
}

func (v *Viewer) tileDistance(key rasterKey) int {
	if key.Document != v.document || key.Rotation != v.rotation || key.Page >= len(v.pages) {
		return math.MaxInt
	}
	if key.Revision != v.pageRevision(key.Page) && !slices.Contains(v.tilePreviews[key.Page], key) {
		return math.MaxInt
	}
	page := v.layout.page(key.Page)
	x, y := float64(key.Size.X)/float64(page.W), float64(key.Size.Y)/float64(page.H)
	left, top := float64(v.scrollX-page.X)*x, float64(v.scrollY-page.Y)*y
	right, bottom := left+float64(v.width)*x, top+float64(v.height)*y
	distance := max(0, left-float64(key.Tile.Max.X), float64(key.Tile.Min.X)-right,
		top-float64(key.Tile.Max.Y), float64(key.Tile.Min.Y)-bottom)
	return int(math.Ceil(distance))
}

func (v *Viewer) removeTile(key rasterKey) {
	if frame := v.tiles[key].frame; frame != nil {
		v.tileBytes -= frame.frameBytes()
	}
	delete(v.tiles, key)
	v.tileRev++
}

func (v *Viewer) tileKeysForPage(page int) []rasterKey {
	for first, key := range v.tileKeys {
		if key.Page == page {
			end := first + 1
			for end < len(v.tileKeys) && v.tileKeys[end].Page == page {
				end++
			}
			return v.tileKeys[first:end]
		}
	}
	return nil
}

func (v *Viewer) trimTiles() {
	budget := v.tileBudget()
	// Bound total entries so zero-byte solid tiles cannot grow the map without limit.
	maxEntries := max(256, budget/(tileSide*tileSide*4)*4)
	if v.tileBytes <= budget && len(v.tiles) <= maxEntries {
		return
	}
	visible := make(map[rasterKey]struct{}, len(v.tileKeys))
	for _, key := range v.tileKeys {
		visible[key] = struct{}{}
	}
	type evictCandidate struct {
		key      rasterKey
		distance int
	}
	candidates := make([]evictCandidate, 0, len(v.tiles))
	for key, entry := range v.tiles {
		if entry.frame == nil {
			continue
		}
		if _, ok := visible[key]; ok {
			continue
		}
		distance := v.tileDistance(key)
		if distance == 0 && v.tilePreviewNeeded(key) {
			// Spend the budget on the only image covering a visible area last.
			distance = -1
		}
		candidates = append(candidates, evictCandidate{key: key, distance: distance})
	}
	slices.SortFunc(candidates, func(a, b evictCandidate) int {
		return cmp.Compare(b.distance, a.distance)
	})
	for _, c := range candidates {
		if v.tileBytes <= budget && len(v.tiles) <= maxEntries {
			return
		}
		v.removeTile(c.key)
	}
}

func (v *Viewer) needsTiles(page int, full rasterKey) bool {
	r := v.layout.page(page)
	return float64(full.Size.X)+1 < float64(r.W)*v.scale || float64(full.Size.Y)+1 < float64(r.H)*v.scale
}

const tileSide = 512

func (v *Viewer) tileRasterSize(page ui.Rect) image.Point {
	area := float64(v.width) * float64(v.height)
	budget := v.tileBudget()
	// Allow for tiles that cross the viewport edge and keep PDFium dimensions bounded.
	scale := min(v.scale, math.Sqrt(float64(budget)*0.6/(4*max(1, area))),
		float64(1<<24)/float64(max(page.W, page.H)))
	return image.Pt(max(1, int(math.Ceil(float64(page.W)*scale))), max(1, int(math.Ceil(float64(page.H)*scale))))
}

func (v *Viewer) visibleTiles(first, last int, all bool) []rasterKey {
	var keys []rasterKey
	maxTiles := max(1, v.tileBudget()/(tileSide*tileSide*4))
	for i := first; i <= last; i++ {
		if !v.layout.Geometry.Exact(i) {
			continue
		}
		if !all && !v.needsTiles(i, v.pageRasterKey(v.layout, i, render.FullPageResolution(v.scale))) {
			continue
		}
		r := v.layout.page(i)
		size := v.tileRasterSize(r)
		visible := v.tileViewport(r, size)
		if visible.Empty() {
			continue
		}
		rev := v.pageRevision(i)
		for row := visible.Min.Y / tileSide * tileSide; row < visible.Max.Y; row += tileSide {
			for col := visible.Min.X / tileSide * tileSide; col < visible.Max.X; col += tileSide {
				box := image.Rect(col, row, min(size.X, col+tileSide), min(size.Y, row+tileSide))
				keys = append(keys, rasterKey{Document: v.document, Page: i, Revision: rev, Rotation: v.rotation, Size: size, Tile: box})
				if len(keys) == maxTiles {
					return keys
				}
			}
		}
	}
	return keys
}

func (v *Viewer) tileViewport(r ui.Rect, size image.Point) image.Rectangle {
	x, y := float64(size.X)/float64(r.W), float64(size.Y)/float64(r.H)
	left, top := max(0, int(float64(v.scrollX-r.X)*x)), max(0, int(float64(v.scrollY-r.Y)*y))
	right := min(size.X, int(math.Ceil(float64(v.scrollX+v.width-r.X)*x)))
	bottom := min(size.Y, int(math.Ceil(float64(v.scrollY+v.height-r.Y)*y)))
	if left >= right || top >= bottom {
		return image.Rectangle{}
	}
	return image.Rect(left, top, right, bottom)
}
