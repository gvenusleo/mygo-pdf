package pdf

import (
	"image"
	"math"
	"slices"

	"github.com/egoist/mygo/ui"
)

func (v *Viewer) rememberTileGrid(page int, keys []rasterKey) {
	if v.tilePreviews == nil {
		v.tilePreviews = make(map[int][]rasterKey)
	}
	v.tilePreviews[page] = keys
}

// tileProjection uses a common device-pixel grid for both raster sizes.
// Shared edges round to the same pixel when the coverage is partitioned.
type tileProjection struct {
	x, y, w, h float64
}

func (v *Viewer) projectTiles(bounds ui.Rect) tileProjection {
	return tileProjection{
		x: (float64(bounds.X) - float64(v.scroll.X)) * v.scale,
		y: (float64(bounds.Y) - float64(v.scroll.Y)) * v.scale,
		w: float64(bounds.W) * v.scale,
		h: float64(bounds.H) * v.scale,
	}
}

func (p tileProjection) rect(region image.Rectangle, size image.Point) image.Rectangle {
	x, y := p.w/float64(size.X), p.h/float64(size.Y)
	return image.Rect(
		int(math.Round(p.x+float64(region.Min.X)*x)), int(math.Round(p.y+float64(region.Min.Y)*y)),
		int(math.Round(p.x+float64(region.Max.X)*x)), int(math.Round(p.y+float64(region.Max.Y)*y)),
	)
}

func (v *Viewer) tileViewportPixels() image.Rectangle {
	return image.Rect(0, 0, int(math.Round(float64(v.width)*v.scale)), int(math.Round(float64(v.height)*v.scale)))
}

func (v *Viewer) drawTilePreview(c *ui.Context, page int, bounds ui.Rect, frame *pageFrame, current []rasterKey) bool {
	previous := v.tilePreviews[page]
	if len(previous) == 0 || len(current) > 0 && previous[0].Size == current[0].Size {
		return false
	}
	size := previous[0].Size
	if frame != nil && (frame.key.Rotation != v.rotation || frame.key.Size.X >= size.X && frame.key.Size.Y >= size.Y) {
		return false
	}
	projection := v.projectTiles(bounds)
	pageRect := projection.rect(image.Rect(0, 0, 1, 1), image.Pt(1, 1))
	visible := pageRect.Intersect(v.tileViewportPixels())
	if visible.Empty() {
		return false
	}
	remaining := []image.Rectangle{visible}
	var draws []tileDraw
	for _, key := range current {
		if v.tiles[key].frame != nil {
			draws, remaining = addTileDraw(draws, remaining, v.tiles[key].frame, projection.rect(key.Tile, key.Size))
		}
	}
	currentCount := len(draws)
	for _, key := range previous {
		if old := v.tiles[key].frame; old != nil {
			draws, remaining = addTileDraw(draws, remaining, old, projection.rect(key.Tile, size))
		}
	}
	if len(draws) == currentCount {
		return false
	}
	if frame != nil {
		draws, _ = addTileDraw(draws, remaining, frame, pageRect)
	}
	pixel := float32(1 / v.scale)
	ui.Box(c.Key("tile preview")).Absolute().Left(0).Top(0).Size(bounds.W, bounds.H).PassThrough().AccessHidden(true).
		Draw(func(p *ui.Painter, r ui.Rect) {
			for _, draw := range draws {
				draw.paint(p, r, pageRect.Min, pixel)
			}
		})
	return true
}

func (v *Viewer) tilePreviewNeeded(key rasterKey) bool {
	if !slices.Contains(v.tilePreviews[key.Page], key) {
		return false
	}
	projection := v.projectTiles(v.layout.page(key.Page))
	area := projection.rect(key.Tile, key.Size).Intersect(v.tileViewportPixels())
	if area.Empty() {
		return false
	}
	remaining := []image.Rectangle{area}
	for _, current := range v.tileKeysForPage(key.Page) {
		if v.tiles[current].frame != nil {
			remaining = cutTileRegion(remaining, projection.rect(current.Tile, current.Size), nil)
			if len(remaining) == 0 {
				return false
			}
		}
	}
	return true
}

type tileDraw struct {
	frame     *pageFrame
	area, dst image.Rectangle
}

func addTileDraw(draws []tileDraw, remaining []image.Rectangle, frame *pageFrame, dst image.Rectangle) ([]tileDraw, []image.Rectangle) {
	remaining = cutTileRegion(remaining, dst, func(part image.Rectangle) {
		draws = append(draws, tileDraw{frame: frame, area: part, dst: dst})
	})
	return draws, remaining
}

// cutTileRegion removes the covered area while keeping disjoint rectangles.
func cutTileRegion(regions []image.Rectangle, cut image.Rectangle, covered func(image.Rectangle)) []image.Rectangle {
	for i := len(regions) - 1; i >= 0; i-- {
		region := regions[i]
		part := region.Intersect(cut)
		if part.Empty() {
			continue
		}
		if covered != nil {
			covered(part)
		}
		regions[i] = regions[len(regions)-1]
		regions = regions[:len(regions)-1]
		for _, piece := range [...]image.Rectangle{
			image.Rect(region.Min.X, region.Min.Y, region.Max.X, part.Min.Y),
			image.Rect(region.Min.X, part.Max.Y, region.Max.X, region.Max.Y),
			image.Rect(region.Min.X, part.Min.Y, part.Min.X, part.Max.Y),
			image.Rect(part.Max.X, part.Min.Y, region.Max.X, part.Max.Y),
		} {
			if !piece.Empty() {
				regions = append(regions, piece)
			}
		}
	}
	return regions
}

func (d tileDraw) paint(p *ui.Painter, bounds ui.Rect, origin image.Point, pixel float32) {
	src := d.frame.key.Region().Size()
	x, y := float32(src.X)/float32(d.dst.Dx()), float32(src.Y)/float32(d.dst.Dy())
	offset := d.area.Min.Sub(d.dst.Min)
	at := d.area.Min.Sub(origin)
	p.ImageRegion(d.frame.bitmap,
		ui.Rect{X: float32(offset.X) * x, Y: float32(offset.Y) * y, W: float32(d.area.Dx()) * x, H: float32(d.area.Dy()) * y},
		ui.Rect{X: bounds.X + float32(at.X)*pixel, Y: bounds.Y + float32(at.Y)*pixel, W: float32(d.area.Dx()) * pixel, H: float32(d.area.Dy()) * pixel},
		ui.ImageOptions{})
}
