package pdf

import (
	"cmp"
	"math"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/layout"
)

const (
	// Leave a little more than one 60 Hz input interval for the next gesture event.
	zoomSettleDelay = 18 * time.Millisecond
	// During a long continuous zoom, allow one bounded whole-page preview upgrade
	// once the target resolution diverges substantially from the cached bitmap.
	zoomMidPreviewInterval = 90 * time.Millisecond
	zoomMidPreviewMinRatio = 1.6
)

type zoomGesture struct {
	until         time.Time
	lastPreviewAt time.Time
	midPreview    rasterKey
	x, y          float32
	settled       bool
	fromScroll    bool
}

func (g zoomGesture) active() bool { return !g.until.IsZero() && !g.settled }

func (v *Viewer) minZoom() float32 { return cmp.Or(v.options.MinZoom, defaultMinZoom) }
func (v *Viewer) maxZoom() float32 { return cmp.Or(v.options.MaxZoom, defaultMaxZoom) }

func (v *Viewer) clampZoom(zoom float32) float32 {
	return max(v.minZoom(), min(v.maxZoom(), zoom))
}

type pageLayout struct{ layout.Layout }

func fitLayout(g layout.Geometry, vp layout.Viewport) pageLayout {
	return pageLayout{g.Fit(vp)}
}

func (v *Viewer) viewport() layout.Viewport {
	return layout.Viewport{
		Width: v.width, Height: v.height, Zoom: v.zoom, Gap: v.gap, FitPage: v.fit == FitPage, Rotation: v.rotation,
	}
}

func (l pageLayout) page(index int) ui.Rect {
	return ui.Rect(l.Page(index))
}

// A page can be selected even when the viewport cannot scroll far enough to center it.
type pageNavigation struct {
	page int
	y    float32
}

func (v *Viewer) setScroll(x, y float32) {
	v.scrollX, v.scrollY = x, y
	v.scrollPending = true
	if v.scrollState != nil {
		v.scrollState.ScrollTo(x, y)
	}
}

func (v *Viewer) navigateTo(page int, y float32) {
	y = max(0, min(y, v.layout.Height-v.height))
	v.setScroll(v.scrollX, y)
	v.navigation = pageNavigation{page: page, y: y}
}

func (v *Viewer) selectedPage() int {
	if v.scrollY == v.navigation.y {
		return v.navigation.page
	}
	return 0
}

func (v *Viewer) anchor() layout.Position {
	if v.scrollY == 0 {
		return layout.Position{Page: -1}
	}
	return v.layout.Anchor(v.scrollY)
}

func (v *Viewer) measure(width, height, gap float32) bool {
	if width <= 0 || height <= 0 {
		return false
	}
	changed := !v.measured || v.width != width || v.height != height || v.gap != gap
	if changed {
		anchor := v.anchor()
		v.measured, v.width, v.height, v.gap = true, width, height, gap
		v.layout = fitLayout(v.layout.Geometry, v.viewport())
		v.setScroll(min(v.scrollX, max(0, v.layout.Width-width)), max(0, min(v.layout.Offset(anchor), v.layout.Height-height)))
	}
	return changed
}

func (v *Viewer) setZoom(zoom, x, y float32) bool {
	zoom = v.clampZoom(zoom)
	if zoom == v.zoom || math.IsNaN(float64(zoom)) || len(v.pages) == 0 {
		return false
	}
	anchor := v.layout.Anchor(v.scrollY + y)
	index := max(0, anchor.Page)
	page := v.layout.page(index)
	fraction := (v.scrollX + x - page.X) / page.W
	v.zoom = zoom
	v.layout = fitLayout(v.layout.Geometry, v.viewport())
	page = v.layout.page(index)
	v.setScroll(
		max(0, min(page.X+fraction*page.W-x, v.layout.Width-v.width)),
		max(0, min(v.layout.Offset(anchor)-y, v.layout.Height-v.height)),
	)
	return true
}

func (v *Viewer) visiblePages() (first, last int) {
	return v.layout.VisiblePages(v.scrollY, v.height)
}
