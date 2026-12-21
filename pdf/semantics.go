package pdf

import (
	"cmp"
	"fmt"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

type semanticLinkKey struct {
	document    uint64
	page, index int
}

func (v *Viewer) linkBounds(page ui.Rect, link pageLink) (ui.Rect, bool) {
	r := link.Bounds
	if v.rotation != 0 {
		r = rotatedRect(r, v.rotation)
	}
	r.X, r.Y, r.W, r.H = r.X*page.W, r.Y*page.H, r.W*page.W, r.H*page.H
	x, y := r.X+page.X, r.Y+page.Y
	return ui.Rect(r), r.W > 0 && r.H > 0 && x < v.scrollX+v.width && x+r.W > v.scrollX &&
		y < v.scrollY+v.height && y+r.H > v.scrollY
}

func (v *Viewer) hasSemanticLink(key semanticLinkKey, first, last int) bool {
	if key.document != v.document || key.page < first || key.page > last || v.cache[key.page].frame == nil {
		return false
	}
	data := v.metadata[key.page].data
	if data == nil || key.index >= len(data.Links) {
		return false
	}
	_, visible := v.linkBounds(v.layout.page(key.page), data.Links[key.index])
	return visible
}

type visibleSemanticLink struct {
	index int
	link  pageLink
	rect  ui.Rect
	label string
}

func (v *Viewer) reconcilePageSemantics(node *pageNode, doc uint64, page int, bounds ui.Rect, frame *pageFrame, data *geometry) {
	if frame == nil || data == nil {
		if node.textEl.Valid() {
			node.textEl.Remove()
			node.textEl, node.text = ui.Element{}, ""
		}
		for i, ln := range node.links {
			ln.el.Remove()
			delete(node.links, i)
		}
		return
	}
	if data.Text != "" {
		if !node.textEl.Valid() || node.text != data.Text {
			if node.textEl.Valid() {
				node.textEl.Remove()
			}
			node.el.Children(func() {
				node.textEl = ui.Box().PassThrough(true).Role(ui.RoleText).Label(data.Text)
			})
			node.text = data.Text
		}
		node.textEl.Place(0, 0, bounds.W, bounds.H)
	} else if node.textEl.Valid() {
		node.textEl.Remove()
		node.textEl, node.text = ui.Element{}, ""
	}
	if v.zoomGesture.active() && !node.el.FocusWithin() {
		// Defer creating links, but keep existing accessibility targets aligned with the page.
		for i, ln := range node.links {
			if i < len(data.Links) {
				if r, visible := v.linkBounds(bounds, data.Links[i]); visible {
					ln.el.Place(r.X, r.Y, r.W, r.H)
					continue
				}
			}
			ln.el.Remove()
			delete(node.links, i)
		}
		return
	}
	var visible []visibleSemanticLink
	minRecreate := len(data.Links)
	for i, link := range data.Links {
		if link.URL != "" && v.options.OnLink == nil || link.URL == "" && link.Page < 0 {
			continue
		}
		r, ok := v.linkBounds(bounds, link)
		if !ok {
			continue
		}
		label := cmp.Or(link.Label, link.URL)
		if label == "" {
			label = fmt.Sprintf(cmp.Or(v.options.Labels.Page, "Page %d"), link.Page+1)
		}
		visible = append(visible, visibleSemanticLink{index: i, link: link, rect: r, label: label})
		if minRecreate == len(data.Links) {
			ln := node.links[i]
			if ln == nil || !ln.el.Valid() || ln.label != label {
				minRecreate = i
			}
		}
	}
	refocusIdx := -1
	if minRecreate < len(data.Links) {
		for i, ln := range node.links {
			if i >= minRecreate {
				if ln.el.Focused() {
					refocusIdx = i
				}
				ln.el.Remove()
				delete(node.links, i)
			}
		}
	}
	for _, vl := range visible {
		i := vl.index
		key := semanticLinkKey{doc, page, i}
		ln := node.links[i]
		if ln == nil || !ln.el.Valid() || ln.label != vl.label {
			if ln != nil && ln.el.Valid() {
				ln.el.Remove()
			}
			if node.links == nil {
				node.links = make(map[int]*linkNode)
			}
			var el ui.Element
			linkCopy := vl.link
			node.el.Children(func() {
				el = ui.Box().Role(ui.RoleLink).Label(vl.label).Focusable().FocusRing(true).PassThrough(true).
					OnClick(func() {
						if key.document == v.document {
							v.openLink(linkCopy)
						}
					}).
					OnFocus(func(focused bool) {
						if focused {
							v.focusedLink = key
						} else if v.focusedLink == key {
							v.focusedLink = semanticLinkKey{}
						}
					})
			})
			ln = &linkNode{el: el, label: vl.label}
			node.links[i] = ln
		}
		ln.pass = node.pass
		ln.el.Place(vl.rect.X, vl.rect.Y, vl.rect.W, vl.rect.H)
		if i == refocusIdx {
			ln.el.Focus(ui.FocusOptions{PreventScroll: true})
		}
	}
	for i, ln := range node.links {
		if ln.pass != node.pass {
			ln.el.Remove()
			delete(node.links, i)
		}
	}
}

func (v *Viewer) paintFindHighlight(p *ui.Painter, page int, bounds ui.Rect) {
	if match := v.findMatch; match != nil && match.Page == page {
		color := s.Palette.Accent.Alpha(0.35)
		for _, box := range match.Boxes {
			v.paintHighlight(p, box, bounds, color)
		}
	}
}

func (v *Viewer) paintHighlight(p *ui.Painter, box pdfium.Rect, bounds ui.Rect, color s.Color) {
	r := ui.Rect(rotatedRect(box, v.rotation))
	if r.W > 0 {
		p.Fill(ui.Rect{
			X: bounds.X + r.X*bounds.W,
			Y: bounds.Y + r.Y*bounds.H,
			W: r.W * bounds.W,
			H: r.H * bounds.H,
		}, color, 0)
	}
}
