package pdf

import (
	"math"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

type pointerDrag struct {
	down  bool
	moved bool
	x, y  float32
	start textPoint
	link  int
}

func (v *Viewer) zoomCentered(zoom float32) { v.zoomImmediately(zoom, v.width/2, v.height/2) }

func (v *Viewer) zoomImmediately(zoom, x, y float32) {
	changed := v.setZoom(zoom, x, y)
	wasActive := v.zoomGesture.active()
	v.stopZoomGesture()
	if changed || wasActive {
		v.zoomGesture = zoomGesture{x: x, y: y, settled: true}
	}
}

func (v *Viewer) stopZoomGesture() {
	if v.cancelZoom != nil {
		v.cancelZoom()
		v.cancelZoom = nil
	}
	v.zoomGesture = zoomGesture{}
}

func (v *Viewer) settleZoomGesture() {
	if v.cancelZoom != nil {
		v.cancelZoom()
		v.cancelZoom = nil
	}
	v.zoomGesture.midPreview = rasterKey{}
	v.zoomGesture.settled = true
}

func (v *Viewer) onPinch(p ui.Pinch) {
	if len(v.pages) == 0 || p.Scale <= 0 {
		return
	}
	now := time.Now()
	if c := ui.Current(); c != nil {
		now = c.Now()
	}
	v.zoomContinuously(v.zoom*p.Scale, p.X, p.Y, now, false)
	v.redraw()
}

func (v *Viewer) onScroll(ev ui.ScrollEvent) bool {
	if v.pendingNavigation != nil && (ev.DX != 0 || ev.DY != 0) {
		v.pendingNavigation = nil
	}
	zoomMod := ev.Mods&(ui.Cmd|ui.Ctrl) != 0
	endPhase := ev.Phase == ui.ScrollEnded || ev.Phase == ui.ScrollCanceled
	if zoomMod {
		if ev.Momentum {
			// Ignore touchpad inertia while zooming so lifting fingers settles once.
			return true
		}
		if ev.DY != 0 {
			zoom := v.zoom * float32(math.Exp(-float64(ev.DY)/160))
			if ev.Precise && !endPhase {
				now := time.Now()
				if c := ui.Current(); c != nil {
					now = c.Now()
				}
				v.zoomContinuously(zoom, ev.X, ev.Y, now, true)
			} else {
				v.zoomImmediately(zoom, ev.X, ev.Y)
			}
			v.redraw()
			return true
		}
		if endPhase && v.zoomGesture.active() && v.zoomGesture.fromScroll {
			v.settleZoomGesture()
			v.redraw()
			return true
		}
		return ev.Phase == ui.ScrollBegan || ev.Phase == ui.ScrollMoved
	}
	if endPhase && v.zoomGesture.active() && v.zoomGesture.fromScroll {
		v.settleZoomGesture()
		v.redraw()
		return true
	}
	if ev.DX != 0 || ev.DY != 0 {
		v.scrollPending = false
	}
	return false
}

func (v *Viewer) zoomContinuously(zoom, x, y float32, now time.Time, fromScroll bool) {
	if v.setZoom(zoom, x, y) {
		lastPreviewAt := v.zoomGesture.lastPreviewAt
		midPreview := v.zoomGesture.midPreview
		if !v.zoomGesture.active() {
			lastPreviewAt = now
			midPreview = rasterKey{}
		}
		v.zoomGesture = zoomGesture{
			until:         now.Add(zoomSettleDelay),
			lastPreviewAt: lastPreviewAt,
			midPreview:    midPreview,
			x:             x,
			y:             y,
			fromScroll:    fromScroll,
		}
		v.scheduleZoomSettle()
	}
}

func (v *Viewer) scheduleZoomSettle() {
	if v.cancelZoom != nil {
		v.cancelZoom()
		v.cancelZoom = nil
	}
	if v.ctx == nil || !v.zoomGesture.active() {
		return
	}
	remaining := max(0, v.zoomGesture.until.Sub(v.ctx.Now()))
	v.cancelZoom = v.ctx.After(remaining, func() {
		v.cancelZoom = nil
		if v.zoomGesture.active() && !v.zoomGesture.until.After(v.ctx.Now()) {
			v.settleZoomGesture()
			v.redraw()
		}
	})
}

func (v *Viewer) onKey(ev ui.KeyEvent) bool {
	if v.overlayEl.Valid() && v.overlayEl.FocusWithin() {
		// Never hijack keys while focus belongs to a host element inside Options.Overlay.
		return false
	}
	if v.editor != nil && v.editor.onKey(ev) {
		return true
	}
	formTextActive := v.editor != nil && v.editor.formTextFocused
	if ev.Mods&(ui.Cmd|ui.Ctrl) != 0 && ev.Mods&^(ui.Cmd|ui.Ctrl) == 0 {
		if formTextActive {
			switch ev.Key {
			case ui.KeyA:
				return v.editor.dispatchFormSelectAll()
			case ui.KeyC:
				return v.editor.dispatchFormCopy(ui.Current(), false)
			case ui.KeyX:
				return v.editor.dispatchFormCopy(ui.Current(), true)
			case ui.KeyV:
				return v.editor.dispatchFormPaste(ui.Current())
			}
		}
		switch ev.Key {
		case ui.KeyC:
			if v.hasSelection {
				v.copySelection(ui.Current())
				return true
			}
			if v.editor != nil && v.editor.copySelected(ui.Current()) {
				return true
			}
			return false
		case ui.KeyV:
			if v.editor != nil && v.editor.pasteCopied() {
				return true
			}
			return false
		}
	}
	if formTextActive && ev.Mods&(ui.Cmd|ui.Ctrl) == 0 {
		// Never swallow typing keys or trigger zoom while editing an AcroForm text field.
		return false
	}
	if ev.Mods&^(ui.Cmd|ui.Ctrl|ui.Shift) != 0 {
		return false
	}
	switch ev.Key {
	case ui.KeyMinus:
		v.zoomCentered(v.zoom / 1.25)
	case ui.KeyEqual:
		v.zoomCentered(v.zoom * 1.25)
	case ui.Key0:
		v.zoomCentered(1)
	default:
		return false
	}
	v.redraw()
	return true
}

func (v *Viewer) copySelection(c *ui.Context) {
	if v.hasSelection && c != nil {
		if v.editor != nil {
			v.editor.copiedAnnot = nil
		}
		v.worker.submitCopy(copyJob{ctx: v.docContext, document: v.document, selected: v.selection, apply: c.WriteClipboard})
	}
}

func (v *Viewer) onPagePointer(doc uint64, page int, ev ui.PointerEvent) {
	if doc != v.document {
		return
	}
	if v.editor != nil && v.editor.onPagePointer(page, ev) {
		return
	}
	bounds := v.layout.page(page)
	data := v.metadata[page].data
	if data == nil || v.cache[page].frame == nil {
		// Allow selecting text markups by click even before page geometry reloads.
		if ev.Kind == ui.PointerRelease && ev.Button == 0 && v.editor != nil && v.editor.tool == ToolSelect {
			v.editor.onSelectClick(page, ev, bounds)
		}
		return
	}
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return
		}
		v.hasSelection = false
		point := rotatedPoint(pdfium.Point{X: ev.X / bounds.W, Y: ev.Y / bounds.H}, -v.rotation)
		bands := v.charBandsForPage(page)
		index := characterAtIndexed(data, bands, point.X, point.Y, false)
		if index < 0 && v.editor != nil && isMarkupTool(v.editor.tool) {
			index = characterNearIndexed(data, bands, point.X, point.Y, 0.025)
		}
		v.pointer = pointerDrag{down: true, x: ev.X, y: ev.Y, start: textPoint{Page: page, Index: index}, link: linkAt(data, point.X, point.Y)}
		v.redraw()
	case ui.PointerMove:
		if v.pointer.down && ev.Button == 0 {
			v.extendSelection(ev.X, ev.Y, bounds)
			v.redraw()
		}
	case ui.PointerRelease:
		if !v.pointer.down || ev.Button != 0 {
			return
		}
		v.extendSelection(ev.X, ev.Y, bounds)
		point := rotatedPoint(pdfium.Point{X: ev.X / bounds.W, Y: ev.Y / bounds.H}, -v.rotation)
		if !v.pointer.moved && !v.hasSelection && v.editor != nil && v.editor.tool == ToolSelect && v.editor.onSelectClick(page, ev, bounds) {
			// Markup click selected the annotation instead of following an underlying link.
		} else if link := v.pointer.link; !v.pointer.moved && link >= 0 && link == linkAt(data, point.X, point.Y) {
			v.openLink(data.Links[link])
		}
		v.pointer = pointerDrag{}
		v.redraw()
	case ui.PointerCancel:
		if v.pointer.down {
			v.pointer = pointerDrag{}
			v.redraw()
		}
	}
}

func (v *Viewer) updatePageCursor(doc uint64, page int, cursor *ui.Signal[s.CursorShape], x, y float32) {
	if doc != v.document || cursor == nil {
		return
	}
	if v.editor != nil {
		if shape, ok := v.editor.pageCursor(page, x, y); ok {
			cursor.Set(shape)
			return
		}
	}
	data := v.metadata[page].data
	if data == nil || v.cache[page].frame == nil {
		cursor.Set(0)
		return
	}
	r := v.layout.page(page)
	if r.W <= 0 || r.H <= 0 {
		cursor.Set(0)
		return
	}
	point := rotatedPoint(pdfium.Point{X: x / r.W, Y: y / r.H}, -v.rotation)
	switch {
	case linkAt(data, point.X, point.Y) >= 0:
		cursor.Set(s.CursorPointer)
	case characterAtIndexed(data, v.charBandsForPage(page), point.X, point.Y, false) >= 0:
		cursor.Set(s.CursorText)
	default:
		cursor.Set(0)
	}
}

func (v *Viewer) extendSelection(xPos, yPos float32, bounds ui.Rect) {
	drag := &v.pointer
	if !drag.moved && math.Hypot(float64(xPos-drag.x), float64(yPos-drag.y)) < 3 {
		return
	}
	drag.moved = true
	if drag.start.Index < 0 {
		return
	}
	x, y := bounds.X+xPos, bounds.Y+yPos
	page := v.layout.FirstPage(y)
	data := v.metadata[page].data
	if data == nil {
		return
	}
	r := v.layout.page(page)
	point := rotatedPoint(pdfium.Point{X: (x - r.X) / r.W, Y: (y - r.Y) / r.H}, -v.rotation)
	if index := characterAtIndexed(data, v.charBandsForPage(page), point.X, point.Y, true); index >= 0 {
		first, last := drag.start, textPoint{Page: page, Index: index}
		if first.Page > last.Page || first.Page == last.Page && first.Index > last.Index {
			first, last = last, first
		}
		v.selection, v.hasSelection = textRange{First: first, Last: last}, true
	}
}

func (v *Viewer) openLink(link pageLink) {
	if link.URL != "" && v.options.OnLink != nil {
		v.options.OnLink(link.URL)
		return
	}
	if link.Page >= 0 && link.Page < len(v.pages) {
		v.navigateToWhenSized(link.Page, func() { v.goToDestination(link.Page, link.Target) })
	}
}

func (v *Viewer) goToDestination(index int, dest pdfium.Destination) {
	if dest.Mode == 0 {
		v.GoToPage(index + 1)
		return
	}
	dest = rotatedDestination(dest, v.rotation)
	position := dest.Position
	if dest.Mode == pdfium.DestinationXYZ && (!dest.HasX || !dest.HasY) {
		current := v.layout.page(v.currentPage())
		if !dest.HasX {
			position.X = max(0, min(1, (v.scrollX-current.X)/current.W))
		}
		if !dest.HasY {
			position.Y = max(0, min(1, (v.scrollY-current.Y)/current.H))
		}
	}
	vp := v.viewport()
	vp.Zoom = 1
	baseScale := fitLayout(v.layout.Geometry, vp).Scale
	size := v.layout.Size(index)
	area := dest.Area
	width := float64(size.Width) * float64(area.W)
	height := float64(size.Height) * float64(area.H)
	availableWidth := float64(max(1, v.width-2*v.gap))
	availableHeight := float64(max(1, v.height-2*v.gap))
	scale := v.layout.Scale
	switch dest.Mode {
	case pdfium.DestinationXYZ:
		if dest.Scale > 0 {
			scale = float64(dest.Scale)
		}
	case pdfium.DestinationFit, pdfium.DestinationFitB, pdfium.DestinationFitR:
		scale = min(availableWidth/width, availableHeight/height)
	case pdfium.DestinationFitH, pdfium.DestinationFitBH:
		scale = availableWidth / width
	case pdfium.DestinationFitV, pdfium.DestinationFitBV:
		scale = availableHeight / height
	}
	if dest.Mode != pdfium.DestinationXYZ {
		if !dest.HasX {
			position.X = area.X
		}
		if !dest.HasY {
			position.Y = area.Y
		}
	}
	v.stopZoomGesture()
	v.zoom = v.clampZoom(float32(scale / baseScale))
	vp.Zoom = v.zoom
	v.layout = fitLayout(v.layout.Geometry, vp)
	page := v.layout.page(index)
	x := page.X + position.X*page.W
	y := page.Y + position.Y*page.H
	if dest.Mode == pdfium.DestinationFit || dest.Mode == pdfium.DestinationFitB || dest.Mode == pdfium.DestinationFitR {
		x -= max(0, v.width-area.W*page.W) / 2
		y -= max(0, v.height-area.H*page.H) / 2
	}
	// An edge coordinate can put the whole target outside the viewport.
	if x >= page.X+page.W || x+v.width <= page.X {
		x = page.X
	}
	if y >= page.Y+page.H || y+v.height <= page.Y {
		y = page.Y
	}
	v.setScroll(max(0, min(x, v.layout.Width-v.width)), v.scrollY)
	v.navigateTo(index+1, y)
}

func linkAt(data *geometry, x, y float32) int {
	return slices.IndexFunc(data.Links, func(link pageLink) bool { return link.Bounds.Contains(x, y) })
}

func isMarkupTool(t Tool) bool {
	return t == ToolHighlight || t == ToolUnderline || t == ToolStrikeout
}

const (
	charBandCount     = 32
	charBandThreshold = 128
)

// charBandIndex partitions normalized character boxes into horizontal strips so
// passive pointer hover and selection drags inspect ~1/32 of a dense page.
type charBandIndex struct {
	bands [charBandCount][]int32
}

func charBandOf(y float32) int {
	b := int(y * charBandCount)
	return max(0, min(charBandCount-1, b))
}

func buildCharBands(chars []pdfium.Rect) *charBandIndex {
	if len(chars) < charBandThreshold {
		return nil
	}
	idx := &charBandIndex{}
	for i, box := range chars {
		if box.W == 0 || box.H == 0 {
			continue
		}
		b0 := charBandOf(box.Y)
		b1 := charBandOf(box.Y + box.H)
		for b := b0; b <= b1; b++ {
			idx.bands[b] = append(idx.bands[b], int32(i))
		}
	}
	return idx
}

func (v *Viewer) charBandsForPage(page int) *charBandIndex {
	entry, ok := v.metadata[page]
	if !ok || entry.data == nil || len(entry.data.Chars) < charBandThreshold {
		return nil
	}
	if entry.bands == nil {
		entry.bands = buildCharBands(entry.data.Chars)
		v.metadata[page] = entry
	}
	return entry.bands
}

func bandMinDistY(band int, y float32) float32 {
	low := float32(band) / charBandCount
	high := float32(band+1) / charBandCount
	if y < low {
		return low - y
	}
	if y > high {
		return y - high
	}
	return 0
}

func characterNear(data *geometry, x, y, maxDist float32) int {
	return characterNearIndexed(data, nil, x, y, maxDist)
}

func characterNearIndexed(data *geometry, bands *charBandIndex, x, y, maxDist float32) int {
	if bands == nil {
		index, limit := -1, maxDist*maxDist
		for i, box := range data.Chars {
			if box.W == 0 || box.H == 0 {
				continue
			}
			dx := max(box.X-x, x-box.X-box.W, 0)
			dy := max(box.Y-y, y-box.Y-box.H, 0)
			if d := dx*dx + dy*dy; d <= limit {
				index, limit = i, d
			}
		}
		return index
	}
	limit := maxDist * maxDist
	index := -1
	best := limit
	found := false
	center := charBandOf(y)
	checkBand := func(b int) {
		for _, ci := range bands.bands[b] {
			i := int(ci)
			box := data.Chars[i]
			dx := max(box.X-x, x-box.X-box.W, 0)
			dy := max(box.Y-y, y-box.Y-box.H, 0)
			d := dx*dx + dy*dy
			if d <= limit && (!found || d < best || (d == best && i > index)) {
				index, best, found = i, d, true
			}
		}
	}
	checkBand(center)
	for delta := 1; center-delta >= 0 || center+delta < charBandCount; delta++ {
		if b := center - delta; b >= 0 {
			dy := bandMinDistY(b, y)
			if dy*dy <= best {
				checkBand(b)
			}
		}
		if b := center + delta; b < charBandCount {
			dy := bandMinDistY(b, y)
			if dy*dy <= best {
				checkBand(b)
			}
		}
	}
	return index
}

func characterAt(data *geometry, x, y float32, nearest bool) int {
	return characterAtIndexed(data, nil, x, y, nearest)
}

func characterAtIndexed(data *geometry, bands *charBandIndex, x, y float32, nearest bool) int {
	if bands == nil {
		index, distance := -1, float32(math.MaxFloat32)
		for i, box := range data.Chars {
			if box.W == 0 || box.H == 0 {
				continue
			}
			if box.Contains(x, y) {
				return i
			}
			if nearest {
				dx := max(box.X-x, x-box.X-box.W, 0)
				dy := max(box.Y-y, y-box.Y-box.H, 0)
				if d := dx*dx + dy*dy; d < distance {
					index, distance = i, d
				}
			}
		}
		return index
	}
	center := charBandOf(y)
	for _, ci := range bands.bands[center] {
		i := int(ci)
		if data.Chars[i].Contains(x, y) {
			return i
		}
	}
	if !nearest {
		return -1
	}
	index, distance := -1, float32(math.MaxFloat32)
	checkBand := func(b int) {
		for _, ci := range bands.bands[b] {
			i := int(ci)
			box := data.Chars[i]
			dx := max(box.X-x, x-box.X-box.W, 0)
			dy := max(box.Y-y, y-box.Y-box.H, 0)
			d := dx*dx + dy*dy
			if d < distance || (d == distance && (index < 0 || i < index)) {
				index, distance = i, d
			}
		}
	}
	checkBand(center)
	for delta := 1; center-delta >= 0 || center+delta < charBandCount; delta++ {
		upDone := center-delta < 0
		downDone := center+delta >= charBandCount
		if !upDone {
			b := center - delta
			dy := bandMinDistY(b, y)
			if dy*dy <= distance {
				checkBand(b)
			} else {
				upDone = true
			}
		}
		if !downDone {
			b := center + delta
			dy := bandMinDistY(b, y)
			if dy*dy <= distance {
				checkBand(b)
			} else {
				downDone = true
			}
		}
		if upDone && downDone {
			break
		}
	}
	return index
}
