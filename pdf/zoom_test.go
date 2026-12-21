package pdf

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/layout"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

func TestZoomRangeOptions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		options, want Options
	}{
		{"defaults", Options{}, Options{MinZoom: 0.5, MaxZoom: 4}},
		{"lower only", Options{MinZoom: 0.25}, Options{MinZoom: 0.25, MaxZoom: 4}},
		{"maximum", Options{MaxZoom: 8}, Options{MinZoom: 0.5, MaxZoom: 8}},
		{"above maximum", Options{MaxZoom: 9}, Options{}},
		{"fixed", Options{MinZoom: 1, MaxZoom: 1}, Options{MinZoom: 1, MaxZoom: 1}},
		{"negative", Options{MinZoom: -1}, Options{}},
		{"min above fit", Options{MinZoom: 2}, Options{}},
		{"max below fit", Options{MaxZoom: 0.75}, Options{}},
		{"NaN", Options{MinZoom: float32(math.NaN())}, Options{}},
		{"infinite", Options{MaxZoom: float32(math.Inf(1))}, Options{}},
		{"underflow risk", Options{MinZoom: math.SmallestNonzeroFloat32}, Options{}},
		{"overflow risk", Options{MaxZoom: math.MaxFloat32}, Options{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want.MaxZoom == 0 {
				// An invalid range must be rejected before the window is used.
				if viewer, err := NewViewer(nil, tc.options); err == nil || viewer != nil {
					t.Fatalf("NewViewer returned %v, %v for an invalid range", viewer, err)
				}
				return
			}
			if err := tc.options.resolveZoomRange(); err != nil || tc.options.MinZoom != tc.want.MinZoom || tc.options.MaxZoom != tc.want.MaxZoom {
				t.Fatalf("resolved range [%g, %g], error %v", tc.options.MinZoom, tc.options.MaxZoom, err)
			}
		})
	}
}

func TestConfiguredZoomAcrossInputs(t *testing.T) {
	v := zoomTestViewer()
	v.options = Options{MinZoom: 0.8, MaxZoom: 1.2}
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.ClickAt(ui.Point{X: 450, Y: 350})
	check := func(want float32) {
		t.Helper()
		s := v.State()
		if s.Zoom != want || s.MinZoom != 0.8 || s.MaxZoom != 1.2 {
			t.Fatalf("zoom = %g, range [%g, %g], want zoom %g within [0.8, 1.2]", s.Zoom, s.MinZoom, s.MaxZoom, want)
		}
	}
	v.SetZoom(100)
	check(1.2)
	v.SetZoom(0)
	check(0.8)
	v.SetFit(FitWidth)
	check(1)
	view.Key(0, ui.KeyMinus)
	check(0.8)
	view.Wheel(ui.Point{X: 400, Y: 300}, 0, -160, false, ui.Ctrl)
	check(1.2)
	view.Wheel(ui.Point{X: 400, Y: 300}, 0, 160, true, ui.Ctrl)
	check(0.8)
	if !v.zoomGesture.active() {
		t.Fatal("precise modifier-wheel input did not start a continuous zoom")
	}
	view.Pinch(ui.Point{X: 400, Y: 300}, 2)
	check(1.2)
	v.goToDestination(0, pdfium.Destination{Mode: pdfium.DestinationXYZ, Scale: 0.1, HasX: true, HasY: true})
	check(0.8)
	if v.zoomGesture.active() {
		t.Fatal("PDF destination left the previous gesture active")
	}
	view.Key(0, ui.Key0)
	check(1)
}

func TestMaxZoomKeepsWheelScrollOnLongDocument(t *testing.T) {
	v := zoomTestViewer()
	v.options.MaxZoom = maxAllowedZoom
	v.fit = FitWidth
	v.pages = make([]pageSize, 100_000)
	for i := range v.pages {
		v.pages[i] = pageSize{Width: 300, Height: 430}
	}
	v.layout = fitLayout(layout.NewGeometry(v.pages), v.viewport())
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	view.Frame()
	v.SetZoom(100)
	v.GoToPage(len(v.pages) - 1)
	view.Frame()
	y := v.scrollY
	view.Scroll(ui.Point{X: 450, Y: 350}, 0, 40)
	if v.zoom != 8 || v.scrollY <= y {
		t.Fatalf("zoom %g, scroll %g -> %g after one wheel increment", v.zoom, y, v.scrollY)
	}
}

func TestContinuousZoomDefersRefinement(t *testing.T) {
	v := zoomTestViewer()
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	// Pinch ends with a 16 ms frame, leaving 2 ms before the 18 ms zoom settle timer fires.
	view.Pinch(ui.Point{X: 680, Y: 480}, 1.5)
	if v.zoom != 1.5 || len(v.wanted) != 1 || v.State().Render != RenderPending {
		t.Fatalf("first zoom: scale %g, raster demand %v, render state %v", v.zoom, v.wanted, v.State().Render)
	}
	preview := v.wanted[0]
	if !v.zoomGesture.active() || !slices.Equal(v.wanted, []rasterKey{preview}) {
		t.Fatal("zoom refined between successive 60 Hz inputs")
	}
	view.Pinch(ui.Point{X: 680, Y: 480}, 1.5)
	if v.zoom != 2.25 || !slices.Equal(v.wanted, []rasterKey{preview}) {
		t.Fatalf("second zoom changed the missing-page preview: %v", v.wanted)
	}
	frame := &pageFrame{key: preview, pixels: image.NewRGBA(preview.Region())}
	if !v.applyRasterResult(preview, frame, nil) {
		t.Fatal("preview could not finish during the gesture")
	}
	view.Pinch(ui.Point{X: 680, Y: 480}, 1.01)
	d, ok := view.NextTimer()
	if !ok || d <= 0 || d > zoomSettleDelay-15*time.Millisecond || len(v.wanted) != 0 || v.State().Render != RenderRefining {
		t.Fatalf("before deadline: timer (%v, %t), wanted %v, state %v", d, ok, v.wanted, v.State().Render)
	}
	view.Advance(d + time.Millisecond)
	if len(v.wanted) == 0 || v.wanted[0].Tile.Empty() || v.zoomGesture.active() {
		t.Fatalf("zoom did not settle into final tiled rendering: %v", v.wanted)
	}
	if distance := v.tileDistanceFromZoomAnchor(v.wanted[0]); distance != 0 {
		t.Fatalf("first final tile misses the anchor by %g squared DIPs", distance)
	}
	for _, key := range v.wanted {
		v.applyRasterResult(key, &pageFrame{key: key, pixels: image.NewRGBA(image.Rectangle{Max: key.Region().Size()})}, nil)
	}
	view.Frame()
	if state := v.State().Render; state != RenderReady {
		t.Fatalf("render state = %v after the final tiles", state)
	}
}

func TestZoomKeepsOldTilesUntilReplaced(t *testing.T) {
	for _, precise := range []bool{false, true} {
		name := "wheel"
		if precise {
			name = "continuous"
		}
		t.Run(name, func(t *testing.T) {
			v := zoomTestViewer()
			view := ui.NewTester(func() { v.View() }, 900, 700)
			t.Cleanup(func() { assertCleanTester(t, view) })
			view.SetScale(2)
			view.Frame()
			v.SetZoom(3)
			view.Frame()
			preview, oldTile, newTile := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 255, 0, 255}, color.RGBA{0, 0, 255, 255}
			install := func(key rasterKey, tint color.RGBA) {
				t.Helper()
				pixels := image.NewRGBA(image.Rectangle{Max: key.Region().Size()})
				draw.Draw(pixels, pixels.Bounds(), image.NewUniform(tint), image.Point{}, draw.Src)
				if !v.applyRasterResult(key, &pageFrame{key: key, pixels: pixels}, nil) {
					t.Fatalf("tile or preview was not requested: %v", key)
				}
			}
			check := func(x, y int, want color.RGBA) {
				t.Helper()
				if got := view.Image().RGBAAt(2*x, 2*y); got != want {
					t.Fatalf("pixel at (%d, %d) = %v, want %v", x, y, got, want)
				}
			}
			for _, key := range v.wanted {
				tint := oldTile
				if key.Tile.Empty() {
					tint = preview
				}
				install(key, tint)
			}
			view.Frame()
			check(450, 350, oldTile)
			view.Wheel(ui.Point{X: 450, Y: 350}, 0, -28, precise, ui.Ctrl)
			check(450, 350, oldTile)
			if v.State().Render != RenderRefining {
				t.Fatal("cached imagery must not complete final rendering")
			}
			if precise {
				view.Pinch(ui.Point{X: 450, Y: 350}, 1.05)
				check(450, 350, oldTile)
				view.Advance(zoomSettleDelay)
			}
			key := v.wanted[0]
			if key.Tile.Empty() || v.tileDistanceFromZoomAnchor(key) != 0 {
				t.Fatalf("first requested tile does not cover the zoom anchor: %v", key)
			}
			install(key, newTile)
			view.Frame()
			check(450, 350, newTile)
			check(750, 350, oldTile)
			for _, key := range v.wanted {
				install(key, newTile)
			}
			view.Frame()
			check(750, 350, newTile)
			if state := v.State().Render; state != RenderReady {
				t.Fatalf("render state = %v after replacing the old tiles", state)
			}
			v.SetZoom(1)
			view.Frame()
			check(450, 350, newTile)
			check(240, 300, preview)
			full := v.wanted[0]
			if !full.Tile.Empty() {
				t.Fatalf("expected a whole-page request at fit scale: %v", full)
			}
			install(full, preview)
			view.Frame()
			check(450, 350, preview)
			v.SetRotation(1)
			if len(v.tiles) != 0 || v.tileBytes != 0 {
				t.Fatal("rotation retained tiles from the previous orientation")
			}
		})
	}
}

func TestTileBudgetKeepsUncoveredPreview(t *testing.T) {
	v := zoomTestViewer()
	v.width, v.height, v.gap, v.scale = 900, 700, 0, 2
	v.pages = []pageSize{{Width: 900, Height: 700}}
	v.layout = fitLayout(layout.NewGeometry(v.pages), v.viewport())
	size := image.Pt(1536, 1536)
	covered := rasterKey{Document: v.document, Size: size, Tile: image.Rect(0, 0, 512, 512)}
	uncovered := rasterKey{Document: v.document, Size: size, Tile: image.Rect(1024, 0, 1536, 512)}
	current := rasterKey{Document: v.document, Size: image.Pt(1024, 1024), Tile: image.Rect(0, 0, 512, 512)}
	v.rememberTileGrid(0, []rasterKey{covered, uncovered})
	v.tileKeys = []rasterKey{current}
	for _, key := range []rasterKey{covered, uncovered, current} {
		v.tiles[key] = cachedPage{frame: &pageFrame{key: key}}
	}
	for page := 1; page < 39; page++ {
		key := current
		key.Page = page
		v.tileKeys = append(v.tileKeys, key)
		v.tiles[key] = cachedPage{frame: &pageFrame{key: key}}
	}
	for _, tile := range v.tiles {
		v.tileBytes += tile.frame.frameBytes()
	}
	v.trimTiles()
	if v.tiles[covered].frame != nil || v.tiles[uncovered].frame == nil || v.tiles[current].frame == nil || v.tileBytes != render.TileBudget {
		t.Fatal("cache pressure did not discard the covered preview first")
	}
}

func TestTileRegionsAreDrawnOnce(t *testing.T) {
	viewport := image.Rect(0, 0, 15, 11)
	frame := &pageFrame{}
	var draws []tileDraw
	remaining := []image.Rectangle{viewport}
	for _, tile := range []image.Rectangle{
		image.Rect(4, 5, 9, 13), image.Rect(-1, 0, 8, 8), image.Rect(3, 0, 13, 10), viewport,
	} {
		draws, remaining = addTileDraw(draws, remaining, frame, tile)
	}
	for y := range viewport.Dy() {
		for x := range viewport.Dx() {
			var count int
			for _, draw := range draws {
				if image.Pt(x, y).In(draw.area) {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("pixel (%d, %d) is drawn %d times", x, y, count)
			}
		}
	}
}

func TestContinuousZoomEndsOnDiscreteZoomOrClear(t *testing.T) {
	v := zoomTestViewer()
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	view.Pinch(ui.Point{X: 450, Y: 350}, 1.25)
	v.SetZoom(2)
	view.Frame()
	if v.zoomGesture.active() || len(v.tileKeys) == 0 {
		t.Fatal("programmatic zoom did not request its final result immediately")
	}
	view.Pinch(ui.Point{X: 450, Y: 350}, 1.25)
	if !v.zoomGesture.active() {
		t.Fatal("expected a zoom gesture before clearing")
	}
	v.Clear()
	view.Advance(zoomSettleDelay)
	if v.zoomGesture.active() || v.zoom != 1 || len(v.wanted) != 0 {
		t.Fatal("clearing the document left obsolete zoom work")
	}
}

func TestContinuousZoomEndsOnDocumentReplacement(t *testing.T) {
	updates := make(chan func(), 12)
	v := newViewer(func(fn func()) { updates <- fn }, testEngine(t))
	t.Cleanup(func() { v.Close(); <-v.Done() })
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.Frame()
	v.LoadBytes(t.Context(), samplePDF(2), OpenDocument)
	await(t, updates, view, func() bool { return v.State().Render == RenderReady })
	v.SetZoom(3)
	view.Frame()
	await(t, updates, view, func() bool { return v.State().Render == RenderReady })
	if v.tileBytes == 0 {
		t.Fatal("expected cached tiles before replacing the document")
	}
	view.Pinch(ui.Point{X: 450, Y: 350}, 1.25)
	v.LoadBytes(t.Context(), samplePDF(3), RefreshDocument)
	await(t, updates, view, func() bool { return len(v.pages) == 3 })
	if v.zoomGesture.active() || v.zoom != 3.75 {
		t.Fatalf("replacement carried the old gesture or lost its zoom: %+v, %g", v.zoomGesture, v.zoom)
	}
	view.Advance(zoomSettleDelay)
	await(t, updates, view, func() bool { return v.State().Render == RenderReady })
	for key := range v.tiles {
		if key.Document != v.document {
			t.Fatalf("replacement retained a tile from document %d", key.Document)
		}
	}
}

func TestZoomSettlesAfterRemount(t *testing.T) {
	v := zoomTestViewer()
	show := ui.NewSignal(true)
	view := ui.NewTester(func() {
		ui.Show(show.Get, func() { v.View() })
	}, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	view.Pinch(ui.Point{X: 450, Y: 350}, 1.5)
	view.Pinch(ui.Point{X: 450, Y: 350}, 1.5)
	if !v.zoomGesture.active() {
		t.Fatal("expected active zoom gesture")
	}
	v.zoomGesture.until = v.zoomGesture.until.Add(100 * time.Millisecond)
	show.Set(false)
	view.Frame()
	show.Set(true)
	view.Frame()
	if !v.zoomGesture.active() || v.cancelZoom == nil || len(v.tileKeys) != 0 {
		t.Fatalf("remount did not reschedule active zoom settle: active=%t cancel=%t tiles=%d", v.zoomGesture.active(), v.cancelZoom != nil, len(v.tileKeys))
	}
	view.Advance(100 * time.Millisecond)
	if v.zoomGesture.active() || len(v.tileKeys) == 0 {
		t.Fatalf("zoom did not settle after remount: active=%t tiles=%d wanted=%v", v.zoomGesture.active(), len(v.tileKeys), v.wanted)
	}
}

func TestDisplayScaleAndScrollPhaseSettle(t *testing.T) {
	v := zoomTestViewer()
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	if v.scale != 2 || len(v.wanted) == 0 {
		t.Fatalf("scale = %g, wanted = %v after SetScale(2)", v.scale, v.wanted)
	}
	sizeAt2x := v.wanted[0].Size
	view.SetZoom(2.5)
	if v.scale != 5 || len(v.wanted) == 0 || v.wanted[0].Size == sizeAt2x {
		t.Fatalf("scale = %g, wanted = %v after SetZoom(2.5) at 2x (prev size %v)", v.scale, v.wanted, sizeAt2x)
	}
	view.SetScale(1)
	view.SetZoom(0.5)
	if v.scale != 0.5 {
		t.Fatalf("scale = %g after SetZoom(0.5) at 1x, want 0.5", v.scale)
	}
	view.SetZoom(1)
	view.SetScale(2)
	pt := ui.Point{X: 450, Y: 350}
	view.SendScroll(pt, ui.ScrollEvent{DY: -160, Precise: true, Phase: ui.ScrollBegan, Mods: ui.Cmd})
	if !v.zoomGesture.active() {
		t.Fatal("expected continuous zoom gesture to start on precise modifier scroll")
	}
	// Push the fallback timer far past SendScroll's 16 ms frame so ScrollEnded is actually tested.
	v.zoomGesture.until = v.zoomGesture.until.Add(100 * time.Millisecond)
	view.SendScroll(pt, ui.ScrollEvent{Precise: true, Phase: ui.ScrollEnded, Mods: ui.Cmd})
	if v.zoomGesture.active() || len(v.tileKeys) == 0 {
		t.Fatalf("ScrollEnded did not settle continuous zoom before timer: active=%t tiles=%d", v.zoomGesture.active(), len(v.tileKeys))
	}
	settledZoom := v.zoom
	view.SendScroll(pt, ui.ScrollEvent{DY: -80, Precise: true, Momentum: true, Mods: ui.Cmd})
	if v.zoom != settledZoom || v.zoomGesture.active() {
		t.Fatalf("post-lift momentum altered settled zoom: %g -> %g, active=%t", settledZoom, v.zoom, v.zoomGesture.active())
	}
	view.Pinch(pt, 1.1)
	v.zoomGesture.until = v.zoomGesture.until.Add(100 * time.Millisecond)
	view.SendScroll(pt, ui.ScrollEvent{Precise: true, Phase: ui.ScrollCanceled})
	if !v.zoomGesture.active() {
		t.Fatal("ScrollCanceled settled an active pinch gesture")
	}
}

func TestMidGesturePreviewWithPartialTileCoverage(t *testing.T) {
	v := zoomTestViewer()
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	v.SetZoom(3)
	view.Frame()

	// Resume zooming after the fallback and only the first sharp tile arrive.
	if len(v.tileKeys) < 2 || len(v.wanted) == 0 || !v.wanted[0].Tile.Empty() {
		t.Fatal("expected a whole-page fallback and multiple tiles")
	}
	fallback := v.wanted[0]
	for _, key := range []rasterKey{fallback, v.tileKeys[0]} {
		pixels := image.NewRGBA(image.Rectangle{Max: key.Region().Size()})
		if !v.applyRasterResult(key, &pageFrame{key: key, pixels: pixels}, nil) {
			t.Fatalf("could not install %v", key)
		}
	}
	view.Frame()
	for range 9 {
		view.Pinch(ui.Point{X: 450, Y: 350}, 1.015)
	}
	prev := v.tilePreviews[0]
	if !v.zoomGesture.active() || len(prev) == 0 || v.tileGridCoversViewport(v.layout.page(0), prev[0].Size, prev) {
		t.Fatal("expected a partially covered viewport during the pinch")
	}
	if len(v.wanted) != 1 || !v.wanted[0].Tile.Empty() || v.wanted[0].Size.X <= fallback.Size.X {
		t.Fatalf("expected a sharper whole-page preview for tile gaps, got %v", v.wanted)
	}
}

func TestPinchUpdatesExistingAccessibleLinks(t *testing.T) {
	v := zoomTestViewer()
	v.metadata = map[int]cachedGeometry{0: {data: &geometry{Links: []pageLink{
		{Label: "Near", Bounds: pdfium.Rect{X: 0.15, Y: 0.15, W: 0.05, H: 0.05}},
		{Label: "Far", Bounds: pdfium.Rect{X: 0.85, Y: 0.85, W: 0.05, H: 0.05}},
	}}}}
	view := ui.NewTester(func() { v.View() }, 900, 700)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.Frame()
	key := v.wanted[0]
	v.applyRasterResult(key, &pageFrame{key: key, pixels: image.NewRGBA(key.Region())}, nil)
	view.Frame()
	near, ok := view.AccessByRole(ui.RoleLink, "Near")
	if !ok || !near.Focusable || near.Bounds.W == 0 {
		t.Fatal("missing near link before zoom")
	}
	if far, ok := view.AccessByRole(ui.RoleLink, "Far"); !ok || !far.Focusable || far.Offscreen {
		t.Fatal("missing far link before zoom")
	}

	view.Pinch(ui.Point{X: 220, Y: 20}, 3)
	if !v.zoomGesture.active() || v.hasSemanticLink(semanticLinkKey{v.document, 0, 1}, 0, 0) {
		t.Fatal("expected the pinch to move the far link outside the viewport")
	}
	if _, ok := view.AccessByRole(ui.RoleLink, "Far"); ok {
		t.Error("offscreen link remained accessible during zoom")
	}
	if got, ok := view.AccessByRole(ui.RoleLink, "Near"); !ok || !got.Focusable || math.Abs(float64(got.Bounds.W-3*near.Bounds.W)) > 0.5 {
		t.Errorf("near link did not scale with the page: before=%v after=%v", near.Bounds, got.Bounds)
	}
}

func TestHighDPITilesSolidAndMidGestureZoom(t *testing.T) {
	v := zoomTestViewer()
	v.metadata = map[int]cachedGeometry{
		0: {data: &geometry{Links: []pageLink{{Bounds: pdfium.Rect{X: 0.42, Y: 0.42, W: 0.1, H: 0.05}, Page: 0}}}},
	}
	view := ui.NewTester(func() { v.View() }, 1920, 1080)
	t.Cleanup(func() { assertCleanTester(t, view) })
	view.SetScale(2)
	view.Frame()

	// Start zoomed out so the page holds a low-resolution bitmap before a sustained pinch in.
	v.SetZoom(0.5)
	view.Frame()
	if len(v.wanted) == 0 || !v.wanted[0].Tile.Empty() {
		t.Fatalf("expected whole-page request at 0.5x, wanted=%v", v.wanted)
	}
	preview := v.wanted[0]
	if !v.applyRasterResult(preview, &pageFrame{key: preview, pixels: image.NewRGBA(preview.Region())}, nil) {
		t.Fatalf("low-res preview was not accepted: %v", preview)
	}
	view.Frame()
	node := v.pageNodes[pageNodeKey{v.document, 0}]
	if node == nil || len(node.links) != 1 {
		t.Fatalf("expected semantic link before pinch, got node=%v", node)
	}
	// Start a sustained continuous pinch past zoomMidPreviewInterval: semantics stay deferred
	// while active, and a stable sharper whole-page mid-gesture preview is requested.
	pageRect := v.layout.page(0)
	center := ui.Point{X: pageRect.X + pageRect.W/2, Y: pageRect.Y + pageRect.H/2}
	view.Pinch(center, 4.5)
	v.zoomGesture.lastPreviewAt = v.zoomGesture.lastPreviewAt.Add(-zoomMidPreviewInterval)
	v.zoomGesture.until = v.zoomGesture.until.Add(100 * time.Millisecond)
	v.metadata[0].data.Links = append(v.metadata[0].data.Links, pageLink{Bounds: pdfium.Rect{X: 0.48, Y: 0.48, W: 0.1, H: 0.05}, Page: 0})
	view.Pinch(center, 1.05)
	if len(node.links) != 1 {
		t.Fatalf("new link was created during active zoom: links=%d", len(node.links))
	}
	if len(v.wanted) != 1 || !v.wanted[0].Tile.Empty() || v.wanted[0].Size.X <= preview.Size.X {
		t.Fatalf("expected sharper mid-gesture preview, wanted=%v (prev %v)", v.wanted, preview.Size)
	}
	mid := v.wanted[0]
	// A subsequent pinch must keep the in-flight mid-gesture preview stable instead of thrashing.
	view.Pinch(center, 1.02)
	if len(v.wanted) != 1 || v.wanted[0] != mid {
		t.Fatalf("mid-gesture preview thrashed on follow-up pinch: got %v, want [%v]", v.wanted, mid)
	}

	// Settle at high zoom on 1920x1080@2x: adaptive tile budget must keep full 2x scale.
	v.settleZoomGesture()
	v.redraw()
	view.Frame()
	if len(node.links) != 2 {
		t.Fatalf("semantic links did not reconcile after zoom settled: links=%d", len(node.links))
	}
	if len(v.tileKeys) == 0 {
		t.Fatal("expected high-DPI tiles after zoom settled")
	}
	pageW := v.layout.page(0).W
	if got, want := float32(v.tileKeys[0].Size.X), 2*pageW; got < want {
		t.Fatalf("1080p 2x tile width = %v, want at least full 2x (%v)", got, want)
	}

	// Solid tiles consume zero cache bytes, paint without a bitmap texture, and reject non-uniform/translucent input.
	tint := color.RGBA{0x12, 0x34, 0x56, 0xff}
	tilePixels := image.NewRGBA(v.tileKeys[0].Region().Sub(v.tileKeys[0].Region().Min))
	draw.Draw(tilePixels, tilePixels.Bounds(), image.NewUniform(tint), image.Point{}, draw.Src)
	col, ok := detectSolidRGBA(tilePixels.Pix)
	if !ok {
		t.Fatal("detectSolidRGBA missed uniform opaque tile")
	}
	tilePixels.Pix[len(tilePixels.Pix)-4] ^= 0xff
	if _, ok := detectSolidRGBA(tilePixels.Pix); ok {
		t.Fatal("detectSolidRGBA accepted a tile differing past the 32-byte prefix")
	}
	translucent := []byte{255, 255, 255, 128, 255, 255, 255, 128}
	if _, ok := detectSolidRGBA(translucent); ok {
		t.Fatal("detectSolidRGBA accepted translucent pixels")
	}
	for _, key := range v.tileKeys {
		if !v.applyRasterResult(key, &pageFrame{key: key, solid: true, solidColor: col}, nil) {
			t.Fatalf("solid tile result was rejected: %v", key)
		}
	}
	if v.tileBytes != 0 || v.tiles[v.tileKeys[0]].frame.bitmap != nil {
		t.Fatalf("solid tiles used bytes=%d or bitmap=%v", v.tileBytes, v.tiles[v.tileKeys[0]].frame.bitmap)
	}
	view.Frame()
	if got := view.Image().RGBAAt(2*int(center.X), 2*int(center.Y)); got != tint {
		t.Fatalf("solid tile did not paint expected color: got %v, want %v", got, tint)
	}

	// Once sharp live tiles cover the page, a sustained pinch must not schedule an invisible whole-page upgrade.
	view.Pinch(center, 1.1)
	v.zoomGesture.lastPreviewAt = v.zoomGesture.lastPreviewAt.Add(-zoomMidPreviewInterval)
	v.zoomGesture.until = v.zoomGesture.until.Add(100 * time.Millisecond)
	view.Pinch(center, 1.05)
	if len(v.wanted) != 0 {
		t.Fatalf("mid-gesture preview ran despite sharper live tile previews: wanted=%v", v.wanted)
	}
}

func zoomTestViewer() *Viewer {
	v := &Viewer{
		worker:   &worker{wake: make(chan struct{}, 1)},
		document: 1, width: 900, height: 700, gap: 12, zoom: 1, scale: 2, fit: FitPage,
		pages: []pageSize{{Width: 300, Height: 430}},
		cache: make(map[int]cachedPage), tiles: make(map[rasterKey]cachedPage),
	}
	v.layout = fitLayout(layout.NewGeometry(v.pages), v.viewport())
	return v
}
