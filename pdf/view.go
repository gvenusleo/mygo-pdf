package pdf

import (
	"cmp"
	"fmt"
	"image"
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

type placedByViewer struct{}

func (placedByViewer) ContentSize() (float32, float32) { return 0, 0 }
func (placedByViewer) Place(float32, float32)          {}

type viewerPlacer struct {
	v       *Viewer
	mountID uint64
}

func (p viewerPlacer) ContentSize() (float32, float32) {
	return p.v.layout.Width, p.v.layout.Height
}

func (p viewerPlacer) Place(w, h float32) {
	if p.v.mountID != p.mountID {
		return
	}
	p.v.place(w, h)
}

type viewerCommandClient struct {
	v *Viewer
}

func (viewerCommandClient) TextForRange(r ui.TextInputRange) (string, ui.TextInputRange) {
	return "", ui.TextInputRange{}
}
func (viewerCommandClient) Selection() ui.TextInputSelection       { return ui.TextInputSelection{} }
func (viewerCommandClient) MarkedRange() (ui.TextInputRange, bool) { return ui.TextInputRange{}, false }
func (c viewerCommandClient) ReplaceText(_ *ui.TextInputRange, text string) {
	if c.v.editor != nil && c.v.editor.formTextFocused && text != "" {
		c.v.editor.dispatchFormReplaceText(text)
	}
}
func (viewerCommandClient) SetMarkedText(*ui.TextInputRange, string, ui.TextInputRange) {}
func (viewerCommandClient) UnmarkText()                                                 {}
func (viewerCommandClient) BoundsForRange(ui.TextInputRange) (ui.Rect, ui.TextInputRange, bool) {
	return ui.Rect{}, ui.TextInputRange{}, false
}
func (viewerCommandClient) IndexForPoint(ui.Point) (int, bool) { return 0, false }
func (c viewerCommandClient) NoInputMethod() bool {
	return c.v.editor == nil || !c.v.editor.formTextFocused
}
func (c viewerCommandClient) ReadOnly() bool {
	return c.v.editor == nil || !c.v.editor.formTextFocused
}

func (c viewerCommandClient) Command(name string, run bool) bool {
	if c.v.editor != nil && c.v.editor.formTextFocused {
		switch name {
		case "selectAll":
			if run {
				c.v.editor.dispatchFormSelectAll()
			}
			return true
		case "copy":
			if run {
				c.v.editor.dispatchFormCopy(c.v.ctx, false)
			}
			return true
		case "cut":
			if run {
				c.v.editor.dispatchFormCopy(c.v.ctx, true)
			}
			return true
		case "paste":
			if run {
				c.v.editor.dispatchFormPaste(c.v.ctx)
			}
			return true
		}
	}
	switch name {
	case "copy":
		if c.v.hasSelection {
			if run {
				c.v.copySelection(c.v.ctx)
			}
			return true
		}
		if c.v.editor != nil && c.v.editor.canCopySelected() {
			if run {
				c.v.editor.copySelected(c.v.ctx)
			}
			return true
		}
		return false
	case "paste":
		if c.v.editor != nil && c.v.editor.copiedAnnot != nil {
			if run {
				c.v.editor.pasteCopied()
			}
			return true
		}
		return false
	default:
		return false
	}
}

type viewportPlacer struct {
	v       *Viewer
	mountID uint64
	scroll  ui.Element
	content ui.Element
}

func (viewportPlacer) ContentSize() (float32, float32) { return 0, 0 }

func (p viewportPlacer) Place(w, h float32) {
	if p.v.mountID != p.mountID {
		return
	}
	p.scroll.Place(0, 0, w, h)
	if w > 0 && h > 0 && (w != p.v.width || h != p.v.height || !p.v.measured) {
		p.content.Relayout()
	}
}

// View builds the scrollable retained viewer.
func (v *Viewer) View() ui.Element {
	v.ensureViewState()
	c := ui.Current()
	return ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.MinWidth(0), s.MinHeight(0)).Children(func() {
		ui.Show(v.hasDocument.Get, func() {
			v.mountViewport(c, true)
		}, func() {
			v.mountViewport(c, false)
		})
	})
}

func (v *Viewer) mountViewport(c *ui.Context, withMenu bool) {
	mount := v.mountID + 1
	v.mountID = mount
	var scroll, content, overlay ui.Element
	box := ui.Box().Style(s.Grow(1), s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.MinHeight(0))
	box.Children(func() {
		scroll = ui.ScrollView().
			Style(s.Overflow(s.ScrollBoth)).
			Label(cmp.Or(v.options.Labels.Document, "PDF document")).
			TextInputClient(viewerCommandClient{v}).
			TrackScroll(v.scrollState).
			OnPinch(v.onPinch).
			OnScroll(v.onScroll).
			OnKey(v.onKey)
		if withMenu {
			scroll.ContextMenu(func(m *ui.Menu) {
				v.contextMenu(m, ui.Current())
			})
		}
		scroll.Children(func() {
			content = ui.Box().
				Style(s.NoShrink(true), s.Width(v.contentW), s.Height(v.contentH)).
				Placer(viewerPlacer{v: v, mountID: mount})
			if v.options.Overlay != nil {
				content.Children(func() {
					overlay = ui.Box().
						Style(s.Position(s.Relative), s.ZIndex(1)).
						PassThrough(true).
						Children(v.options.Overlay)
				})
			}
		})
	})
	box.Placer(viewportPlacer{v: v, mountID: mount, scroll: scroll, content: content})
	v.ctx, v.scrollEl, v.contentEl, v.overlayEl, v.mounted = c, scroll, content, overlay, true
	v.hasOffset = false
	v.pageNodes = make(map[pageNodeKey]*pageNode)
	if v.scrollX != 0 || v.scrollY != 0 {
		v.scrollPending = true
		v.scrollState.ScrollTo(v.scrollX, v.scrollY)
	}
	v.watchWindowState(c, mount)
	ui.OnCleanup(func() {
		if v.mountID != mount {
			return
		}
		if v.cancelZoom != nil {
			v.cancelZoom()
			v.cancelZoom = nil
		}
		v.mounted = false
		v.hasOffset = false
		v.ctx = nil
		v.scrollEl = ui.Element{}
		v.contentEl = ui.Element{}
		v.overlayEl = ui.Element{}
		clear(v.pageNodes)
		v.pageNodes = nil
		v.focusedLink = semanticLinkKey{}
	})
}

type viewportMetrics struct {
	scale float64
	gap   float32
}

func (v *Viewer) watchWindowState(c *ui.Context, mount uint64) {
	ui.Watch(func() viewportMetrics {
		return viewportMetrics{
			scale: float64(c.Scale().Get() * c.Zoom()),
			gap:   c.Theme().Space(3),
		}
	}, func(next, _ viewportMetrics) {
		if v.mountID != mount || v.closed {
			return
		}
		scaleChanged := v.setScale(next.scale)
		gapChanged := v.measured && v.themeGap != next.gap
		v.themeGap = next.gap
		if scaleChanged || gapChanged {
			v.redraw()
		}
	})
}

func (v *Viewer) place(w, h float32) {
	if !v.mounted || v.ctx == nil {
		return
	}
	v.placing = true
	defer func() { v.placing = false }()

	// Observe content visibility so MyGo re-runs place when scrollEl scrolls.
	_ = v.contentEl.Shown()
	bounds := v.scrollEl.Bounds()
	if bounds.W > 0 && bounds.H > 0 {
		v.measure(bounds.W, bounds.H, v.themeGap)
		v.resolveRefresh(true)
	}
	scrollLayout := v.scrollEl.LayoutBounds()
	contentLayout := v.contentEl.LayoutBounds()
	v.syncScrollOnPlace(scrollLayout.X-contentLayout.X, scrollLayout.Y-contentLayout.Y, scrollLayout.W > 0 && scrollLayout.H > 0)
	v.contentW.Set(v.layout.Width)
	v.contentH.Set(v.layout.Height)
	v.syncOverlayLayout()

	if v.selectedPage() == 0 {
		v.navigation = pageNavigation{}
	}
	if len(v.pages) == 0 {
		if v.focusedLink.document != 0 && v.scrollEl.FocusWithin() {
			v.scrollEl.Focus()
		}
		v.focusedLink = semanticLinkKey{}
		for k, node := range v.pageNodes {
			node.el.Remove()
			delete(v.pageNodes, k)
		}
		if v.overlayEl.Valid() {
			v.overlayEl.Place(0, 0, 0, 0)
		}
		return
	}
	first, last := v.visiblePages()
	for page := range v.tilePreviews {
		if page < first || page > last {
			delete(v.tilePreviews, page)
			v.tileRev++
		}
	}
	if v.zoomGesture.active() {
		if !v.zoomGesture.until.After(v.ctx.Now()) {
			v.settleZoomGesture()
		} else if v.cancelZoom == nil {
			v.scheduleZoomSettle()
		}
	}
	hadFocus := v.scrollEl.FocusWithin()
	lostFocusedLink := hadFocus && v.focusedLink.document != 0 && !v.hasSemanticLink(v.focusedLink, first, last)

	demand := v.requestVisible(first, last)
	v.currentDemand = demand
	if v.editor != nil {
		v.editor.ensureVisibleAnnotations(first, last)
	}
	v.notify()

	v.reconcilePages(first, last, demand)
	if lostFocusedLink {
		v.scrollEl.Focus()
		v.focusedLink = semanticLinkKey{}
	}
}

func (v *Viewer) syncScrollOnPlace(offsetX, offsetY float32, ready bool) {
	if len(v.pages) == 0 {
		v.scrollPending = false
		if ready {
			v.lastOffsetX, v.lastOffsetY, v.hasOffset = offsetX, offsetY, true
		}
		return
	}
	if !ready {
		return
	}
	maxX, maxY := max(0, v.layout.Width-v.width), max(0, v.layout.Height-v.height)
	targetX := max(0, min(v.scrollX, maxX))
	targetY := max(0, min(v.scrollY, maxY))
	moved := v.hasOffset && (math.Abs(float64(offsetX-v.lastOffsetX)) > 0.5 || math.Abs(float64(offsetY-v.lastOffsetY)) > 0.5)
	atTarget := math.Abs(float64(offsetX-targetX)) <= 0.5 && math.Abs(float64(offsetY-targetY)) <= 0.5
	if v.scrollPending {
		if atTarget {
			v.scrollPending = false
		} else if moved {
			v.scrollPending = false
			v.scrollX = max(0, min(offsetX, maxX))
			v.scrollY = max(0, min(offsetY, maxY))
		}
	} else {
		v.scrollX = max(0, min(offsetX, maxX))
		v.scrollY = max(0, min(offsetY, maxY))
	}
	v.lastOffsetX, v.lastOffsetY, v.hasOffset = offsetX, offsetY, true
}

func (v *Viewer) syncOverlayLayout() {
	if v.layoutRev == nil {
		return
	}
	var editRev uint64
	if v.editor != nil {
		editRev = v.editor.revision
	}
	key := overlayLayoutKey{
		doc:      v.document,
		editRev:  editRev,
		pages:    len(v.pages),
		rotation: v.rotation,
		scale:    v.layout.Scale,
		width:    v.layout.Width,
		height:   v.layout.Height,
		viewW:    v.width,
		viewH:    v.height,
	}
	if key != v.lastOverlayKey {
		v.lastOverlayKey = key
		v.layoutRev.Set(v.layoutRev.Peek() + 1)
	}
}

func (v *Viewer) reconcilePages(first, last int, demand pageRasterDemand) {
	v.placePass++
	doc := v.document
	for key, node := range v.pageNodes {
		if key.document != doc || key.page < first || key.page > last {
			node.el.Remove()
			delete(v.pageNodes, key)
		}
	}
	// Create missing pages and move pages added ahead of existing children into
	// reading order without rebuilding already-visible pages or disturbing focus.
	// Keep host overlayEl as the last child so host overlays always paint above pages.
	var nextEl ui.Element
	if v.overlayEl.Valid() {
		nextEl = v.overlayEl
	}
	for i := last; i >= first; i-- {
		key := pageNodeKey{doc, i}
		node := v.pageNodes[key]
		if node == nil || !node.el.Valid() {
			node = v.makePageNode(doc, i)
			v.pageNodes[key] = node
			if nextEl.Valid() {
				node.el.ReparentBefore(v.contentEl, nextEl)
			}
		}
		nextEl = node.el
	}
	for i := first; i <= last; i++ {
		node := v.pageNodes[pageNodeKey{doc, i}]
		node.pass = v.placePass
		r := v.layout.page(i)
		frame := v.cache[i].frame
		data := v.metadata[i].data
		v.updatePageTilePreviews(i, r, frame, demand)
		node.el.Place(r.X, r.Y, r.W, r.H)
		v.reconcilePageError(node, i, r, frame, demand)
		v.reconcilePageSemantics(node, doc, i, r, frame, data)
		state := v.buildPagePaintState(doc, i, r, frame, data, demand)
		if !node.hasPainted || node.painted != state {
			node.painted, node.hasPainted = state, true
			node.el.Repaint()
		}
	}
	if v.overlayEl.Valid() {
		v.overlayEl.Place(0, 0, v.layout.Width, v.layout.Height)
	}
}

func (v *Viewer) buildPagePaintState(doc uint64, index int, r ui.Rect, frame *pageFrame, data *geometry, demand pageRasterDemand) pagePaintState {
	hasTiles := len(v.tileKeysForPage(index)) > 0 || len(v.tilePreviews[index]) > 0
	var tileRev uint64
	var pageX, pageY, scrollX, scrollY, viewW, viewH float32
	if hasTiles {
		tileRev = v.tileRev
		pageX, pageY = r.X, r.Y
		scrollX, scrollY, viewW, viewH = v.scrollX, v.scrollY, v.width, v.height
	}
	var match *pdfium.Match
	if v.findMatch != nil && v.findMatch.Page == index {
		match = v.findMatch
	}
	var hasSel bool
	var selFirst, selLast textPoint
	if v.hasSelection && index >= v.selection.First.Page && index <= v.selection.Last.Page {
		hasSel = true
		if index == v.selection.First.Page {
			selFirst = v.selection.First
		}
		if index == v.selection.Last.Page {
			selLast = v.selection.Last
		}
	}
	var overlayRev uint64
	if v.editor != nil {
		overlayRev = v.editor.overlayRev
	}
	return pagePaintState{
		doc:        doc,
		frame:      frame,
		data:       data,
		rotation:   v.rotation,
		w:          r.W,
		h:          r.H,
		deferred:   demand.preview.Scale != 0,
		tileAll:    demand.tileAll,
		scale:      v.scale,
		hasTiles:   hasTiles,
		tileRev:    tileRev,
		pageX:      pageX,
		pageY:      pageY,
		scrollX:    scrollX,
		scrollY:    scrollY,
		viewW:      viewW,
		viewH:      viewH,
		match:      match,
		hasSel:     hasSel,
		selFirst:   selFirst,
		selLast:    selLast,
		overlayRev: overlayRev,
	}
}

func (v *Viewer) makePageNode(doc uint64, index int) *pageNode {
	cursor := ui.NewSignal(s.CursorShape(0))
	label := fmt.Sprintf(cmp.Or(v.options.Labels.Page, "Page %d"), index+1)
	var el ui.Element
	v.contentEl.Children(func() {
		el = ui.Box().
			Placer(placedByViewer{}).
			Role(ui.RoleGroup).
			Label(label).
			Style(s.Overflow(s.Clip), s.Cursor(cursor)).
			OnPointer(func(ev ui.PointerEvent) {
				v.onPagePointer(doc, index, ev)
			}).
			OnPointerMove(func(x, y float32) {
				v.updatePageCursor(doc, index, cursor, x, y)
			}).
			OnHover(func(in bool) {
				if !in {
					cursor.Set(0)
				}
			}).
			Draw(func(p *ui.Painter, r ui.Rect) {
				v.paintPage(p, r, doc, index)
			})
	})
	return &pageNode{el: el, cursor: cursor}
}

func (v *Viewer) reconcilePageError(node *pageNode, index int, r ui.Rect, frame *pageFrame, demand pageRasterDemand) {
	var msg string
	if frame == nil {
		if err := v.pageRasterError(index, demand); err != nil {
			msg = err.Error()
		}
	}
	if msg == "" {
		if node.errEl.Valid() {
			node.errEl.Remove()
			node.errEl, node.errText = ui.Element{}, ""
		}
		return
	}
	if !node.errEl.Valid() || node.errText != msg {
		if node.errEl.Valid() {
			node.errEl.Remove()
		}
		node.el.Children(func() {
			node.errEl = ui.Box().
				Style(s.Background(s.Palette.Background), s.Align(s.Center), s.Justify(s.Center)).
				Children(func() {
					ui.Text(msg).Style(s.TextColor(s.Palette.TextMuted))
				})
		})
		node.errText = msg
	}
	node.errEl.Place(0, 0, r.W, r.H)
}

func (v *Viewer) updatePageTilePreviews(page int, bounds ui.Rect, frame *pageFrame, demand pageRasterDemand) {
	deferred := demand.preview.Scale != 0
	current := v.tileKeysForPage(page)
	if deferred {
		current = nil
	}
	if !deferred && v.tilesCoverViewport(page, bounds) {
		v.rememberTileGrid(page, current)
		return
	}
	if len(v.tilePreviews[page]) > 0 {
		full := v.pageRasterKey(v.layout, page, render.FullPageResolution(v.scale))
		if !deferred && !demand.tileAll && !v.needsTiles(page, full) && frame != nil && frame.key == full {
			delete(v.tilePreviews, page)
			v.tileRev++
		}
		return
	}
	for _, key := range current {
		if v.tiles[key].frame != nil {
			v.rememberTileGrid(page, current)
			break
		}
	}
}

func (v *Viewer) contextMenu(m *ui.Menu, c *ui.Context) {
	if v.closed || len(v.pages) == 0 {
		return
	}
	if v.options.ContextMenu != nil {
		v.options.ContextMenu(m)
		return
	}
	doc := v.document
	valid := func() bool { return !v.closed && v.document == doc }
	labels := v.options.Labels
	m.Item(cmp.Or(labels.Copy, "Copy")).Shortcut(ui.Cmd, ui.KeyC).Disabled(!v.hasSelection).OnClick(func() {
		if valid() {
			v.copySelection(c)
		}
	})
	m.Separator()
	m.Item(cmp.Or(labels.ZoomIn, "Zoom in")).Disabled(v.zoom >= v.maxZoom()).OnClick(func() {
		if valid() {
			v.zoomCentered(v.zoom * 1.25)
			v.redraw()
		}
	})
	m.Item(cmp.Or(labels.ZoomOut, "Zoom out")).Disabled(v.zoom <= v.minZoom()).OnClick(func() {
		if valid() {
			v.zoomCentered(v.zoom / 1.25)
			v.redraw()
		}
	})
	m.Item(cmp.Or(labels.FitWidth, "Fit width")).Disabled(v.zoom == 1 && v.fit == FitWidth).OnClick(func() {
		if valid() {
			v.SetFit(FitWidth)
		}
	})
	m.Item(cmp.Or(labels.FitPage, "Fit page")).Disabled(v.zoom == 1 && v.fit == FitPage).OnClick(func() {
		if valid() {
			v.SetFit(FitPage)
		}
	})
	if openExternal := v.options.OpenExternal; openExternal != nil &&
		(v.options.CanOpenExternal == nil || v.options.CanOpenExternal()) {
		m.Separator()
		m.Item(cmp.Or(labels.OpenExternal, "Open in default app")).OnClick(func() {
			if valid() && (v.options.CanOpenExternal == nil || v.options.CanOpenExternal()) {
				openExternal()
			}
		})
	}
}

func (v *Viewer) paintPage(p *ui.Painter, bounds ui.Rect, doc uint64, index int) {
	if doc != v.document || index < 0 || index >= len(v.pages) {
		return
	}
	frame := v.cache[index].frame
	v.paintPageBitmaps(p, bounds, v.layout.page(index), index, frame, v.currentDemand)
	var base *dragBaseFrame
	if v.editor != nil {
		base = v.editor.dragBaseForPage(doc, index)
	}
	if base != nil {
		paintRegionBitmap(p, bounds, base.fullSize, base.region, base.under)
	}
	hasContent := frame != nil || base != nil || len(v.tileKeysForPage(index)) > 0 || len(v.tilePreviews[index]) > 0
	if hasContent {
		v.paintFindHighlight(p, index, bounds)
		if data := v.metadata[index].data; data != nil {
			v.paintSelectionHighlight(p, index, data, bounds)
		}
		if v.editor != nil {
			v.editor.paintPageOverlay(p, index, bounds)
		}
	}
}

func (v *Viewer) paintPageBitmaps(p *ui.Painter, bounds, pageRect ui.Rect, page int, frame *pageFrame, demand pageRasterDemand) {
	deferred := demand.preview.Scale != 0
	current := v.tileKeysForPage(page)
	if deferred {
		current = nil
	}
	if !deferred && v.tilesCoverViewport(page, pageRect) {
		v.paintTiles(p, bounds, page, current)
		return
	}
	// When only the page revision changed at identical tile resolution (during an edit),
	// keep painting the previous tile grid with exact paintTiles coordinates until all
	// updated tiles arrive—avoiding viewport rounding shifts and partial-tile tearing.
	if !deferred && len(current) > 0 {
		if prev := v.tilePreviews[page]; len(prev) > 0 && prev[0].Size == current[0].Size && prev[0].Revision != current[0].Revision {
			if v.paintSameSizeTileTransition(p, bounds, page, frame, current, prev) {
				return
			}
		}
	}
	if len(v.tilePreviews[page]) > 0 {
		full := v.pageRasterKey(v.layout, page, render.FullPageResolution(v.scale))
		if deferred || demand.tileAll || v.needsTiles(page, full) || frame == nil || frame.key != full {
			if draws, origin, pixel, ok := v.prepareTilePreview(page, pageRect, frame, current); ok {
				paintTilePreview(p, bounds, draws, origin, pixel)
				return
			}
		}
	}
	if frame != nil {
		v.paintPreviewImage(p, frame, bounds)
	}
	v.paintTiles(p, bounds, page, current)
}

func (v *Viewer) paintSameSizeTileTransition(p *ui.Painter, bounds ui.Rect, page int, fallback *pageFrame, current, prev []rasterKey) bool {
	prevByTile := make(map[image.Rectangle]*pageFrame, len(prev))
	for _, pk := range prev {
		if f := v.tiles[pk].frame; f != nil {
			prevByTile[pk.Tile] = f
		}
	}
	if len(prevByTile) == 0 {
		return false
	}
	// If any visible tile slot is missing from the previous grid (e.g. user scrolled
	// mid-edit), paint the whole-page fallback underneath to avoid gaps.
	missingSlot := false
	for _, k := range current {
		if prevByTile[k.Tile] == nil && v.tiles[k].frame == nil {
			missingSlot = true
			break
		}
	}
	if missingSlot && fallback != nil {
		v.paintPreviewImage(p, fallback, bounds)
	}
	for _, key := range current {
		// Hold the consistent previous-revision tile until tilesCoverViewport flips
		// atomically, preventing partial double-blending under pendingOverlay.
		f := prevByTile[key.Tile]
		if f == nil {
			f = v.tiles[key].frame
		}
		if f == nil {
			continue
		}
		paintOneTile(p, bounds, key, f)
	}
	return true
}

func (v *Viewer) paintPreviewImage(p *ui.Painter, frame *pageFrame, bounds ui.Rect) {
	rotation := (v.rotation - frame.key.Rotation) & 3
	w, h := bounds.W, bounds.H
	if rotation%2 != 0 {
		w, h = h, w
	}
	dst := ui.Rect{X: bounds.X + (bounds.W-w)/2, Y: bounds.Y + (bounds.H-h)/2, W: w, H: h}
	if rotation != 0 {
		p.Transform(ui.Rotation(float32(rotation*90)).Around(bounds.X+bounds.W/2, bounds.Y+bounds.H/2), func() {
			p.Image(frame.bitmap, dst, ui.Contain)
		})
	} else {
		p.Image(frame.bitmap, dst, ui.Contain)
	}
}

func (v *Viewer) tilesCoverViewport(page int, bounds ui.Rect) bool {
	keys := v.tileKeysForPage(page)
	return len(keys) > 0 && v.tileGridCoversViewport(bounds, keys[0].Size, keys)
}

func (v *Viewer) tileGridCoversViewport(bounds ui.Rect, size image.Point, keys []rasterKey) bool {
	visible := v.tileViewport(bounds, size)
	if visible.Empty() {
		return false
	}
	missing := int64(visible.Dx()) * int64(visible.Dy())
	for _, key := range keys {
		if v.tiles[key].frame != nil {
			part := key.Tile.Intersect(visible)
			missing -= int64(part.Dx()) * int64(part.Dy())
		}
	}
	return missing == 0
}

func (v *Viewer) paintTiles(p *ui.Painter, bounds ui.Rect, page int, keys []rasterKey) {
	for _, key := range keys {
		if key.Page != page {
			continue
		}
		frame := v.tiles[key].frame
		if frame == nil {
			continue
		}
		paintOneTile(p, bounds, key, frame)
	}
}

func regionDstRect(bounds ui.Rect, fullSize image.Point, region image.Rectangle) ui.Rect {
	x, y := bounds.W/float32(fullSize.X), bounds.H/float32(fullSize.Y)
	x0 := bounds.X + float32(region.Min.X)*x
	y0 := bounds.Y + float32(region.Min.Y)*y
	x1 := bounds.X + float32(region.Max.X)*x
	y1 := bounds.Y + float32(region.Max.Y)*y
	return ui.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

func paintRegionBitmap(p *ui.Painter, bounds ui.Rect, fullSize image.Point, region image.Rectangle, bmp *ui.Bitmap) {
	if bmp == nil || fullSize.X <= 0 || fullSize.Y <= 0 || region.Empty() {
		return
	}
	p.Image(bmp, regionDstRect(bounds, fullSize, region), ui.FillBox)
}

func paintOneTile(p *ui.Painter, bounds ui.Rect, key rasterKey, frame *pageFrame) {
	dst := regionDstRect(bounds, key.Size, key.Tile)
	if frame.solid {
		p.Fill(dst, frame.solidColor, 0)
		return
	}
	p.Image(frame.bitmap, dst, ui.FillBox)
}

func (v *Viewer) paintSelectionHighlight(p *ui.Painter, page int, data *geometry, bounds ui.Rect) {
	if !v.hasSelection || page < v.selection.First.Page || page > v.selection.Last.Page {
		return
	}
	color := s.Palette.Selection
	canonicalBounds := bounds
	if v.rotation%2 != 0 {
		canonicalBounds.W, canonicalBounds.H = bounds.H, bounds.W
	}
	forEachSelectionLine(page, v.selection, data, canonicalBounds, func(line ui.Rect) {
		v.paintHighlight(p, pdfium.Rect(line), bounds, color)
	})
}

func sameSelectionLine(a, b, page ui.Rect, vertical bool) bool {
	inline, cross := page.W, page.H
	if vertical {
		a = ui.Rect{X: a.Y, Y: a.X, W: a.H, H: a.W}
		b = ui.Rect{X: b.Y, Y: b.X, W: b.H, H: b.W}
		inline, cross = cross, inline
	}
	// Bridge word spacing, but stop at a different line or a wide column gap.
	overlap := min(a.Y+a.H, b.Y+b.H) - max(a.Y, b.Y)
	gap := max(a.X-b.X-b.W, b.X-a.X-a.W)
	return overlap >= min(a.H, b.H)/2 && gap*inline <= max(a.H, b.H)*cross
}
