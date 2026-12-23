package pdf

import (
	"cmp"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// inlineTextEdit tracks an active on-page TextArea used to enter or modify
// AnnotationTextBox or AnnotationNote contents directly over a PDF page.
type inlineTextEdit struct {
	active     bool
	isNote     bool
	page       int
	annotID    AnnotationID
	origText   string
	rect       PageRect
	color      RGBA
	fillColor  RGBA
	hasFill    bool
	fontSize   float32
	fontFamily string
	signal     *ui.Signal[string]
	el         *ui.TextAreaElement
	mountDoc   uint64
	mountPage  int
	mountPx    float32
	mountPad   float32
	needsFocus bool
	hasFocused bool
}

func (e *Editor) beginInlineTextNew(page int, r PageRect) {
	e.commitInlineText()
	size := e.v.layout.Geometry.Size(page)
	fontSize := e.style.FontSize
	if fontSize <= 0 {
		fontSize = 12
	}
	fontSize = max(float32(6), fontSize)
	scale := e.pageScale(page, e.v.layout.page(page))
	if scale <= 0 {
		scale = 1
	}
	minW := max(float32(40), 80/scale)
	minH := max(float32(24), max(28/scale, fontSize*1.8+10/scale))
	if r.W < 40 {
		r.W = max(float32(180), minW)
	} else if r.W < minW {
		r.W = minW
	}
	if r.H < minH {
		r.H = max(float32(36), minH)
	}
	if size.Width > 0 {
		r.W = min(r.W, max(float32(20), size.Width-4/scale))
		r.X = max(2/scale, min(r.X, max(2/scale, size.Width-r.W-2/scale)))
	}
	if size.Height > 0 {
		r.H = min(r.H, max(float32(20), size.Height-4/scale))
		r.Y = max(2/scale, min(r.Y, max(2/scale, size.Height-r.H-2/scale)))
	}
	e.tool = ToolSelect
	e.setSelected("", -1)
	e.inlineEdit = inlineTextEdit{
		active:     true,
		page:       page,
		rect:       r,
		color:      e.effectiveColor(ToolTextBox),
		fillColor:  e.style.FillColor,
		hasFill:    e.style.HasFill,
		fontSize:   fontSize,
		fontFamily: e.style.FontFamily,
		signal:     ui.NewSignal(""),
		needsFocus: true,
	}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) beginInlineTextEdit(page int, a Annotation) {
	e.commitInlineText()
	color := a.Color
	if color.A == 0 {
		color = e.effectiveColor(ToolTextBox)
	}
	fontSize := a.FontSize
	if fontSize <= 0 {
		fontSize = max(float32(6), cmp.Or(e.style.FontSize, float32(12)))
	}
	e.setSelected(a.ID, page)
	e.inlineEdit = inlineTextEdit{
		active:     true,
		page:       page,
		annotID:    a.ID,
		origText:   a.Contents,
		rect:       a.Rect,
		color:      color,
		fillColor:  a.FillColor,
		hasFill:    a.HasFill,
		fontSize:   fontSize,
		fontFamily: a.FontFamily,
		signal:     ui.NewSignal(a.Contents),
		needsFocus: true,
	}
	e.requestDragBase(page, a.ID)
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) beginInlineNoteNew(page int, pt PagePoint) {
	e.commitInlineText()
	const iconSize = 24
	r := PageRect{X: pt.X - iconSize/2, Y: pt.Y - iconSize/2, W: iconSize, H: iconSize}
	size := e.v.layout.Geometry.Size(page)
	if size.Width > 0 {
		r.X = max(0, min(r.X, max(0, size.Width-r.W)))
	}
	if size.Height > 0 {
		r.Y = max(0, min(r.Y, max(0, size.Height-r.H)))
	}
	e.tool = ToolSelect
	e.setSelected("", -1)
	e.inlineEdit = inlineTextEdit{
		active:     true,
		isNote:     true,
		page:       page,
		rect:       r,
		color:      e.effectiveColor(ToolNote),
		fontSize:   12,
		signal:     ui.NewSignal(""),
		needsFocus: true,
	}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) beginInlineNoteEdit(page int, a Annotation) {
	e.commitInlineText()
	color := a.Color
	if color.A == 0 {
		color = e.effectiveColor(ToolNote)
	}
	e.setSelected(a.ID, page)
	e.inlineEdit = inlineTextEdit{
		active:     true,
		isNote:     true,
		page:       page,
		annotID:    a.ID,
		origText:   a.Contents,
		rect:       a.Rect,
		color:      color,
		fontSize:   12,
		signal:     ui.NewSignal(a.Contents),
		needsFocus: true,
	}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) cancelInlineText() {
	if !e.inlineEdit.active {
		return
	}
	e.detachInlineTextEl()
	e.inlineEdit = inlineTextEdit{}
	e.dragBase = dragBaseFrame{}
	e.overlayRev++
	e.v.redraw()
}

func (e *Editor) commitInlineText() {
	if !e.inlineEdit.active {
		return
	}
	st := e.inlineEdit
	e.detachInlineTextEl()
	e.inlineEdit = inlineTextEdit{}
	e.overlayRev++

	text := strings.TrimRight(st.signal.Peek(), "\r\n")
	if st.isNote {
		e.commitInlineNote(st, text)
		return
	}
	rect := expandedTextBoxRect(st.rect, text, st.fontSize, e.v.layout.Geometry.Size(st.page))
	if st.annotID == "" {
		if strings.TrimSpace(text) != "" {
			spec := AnnotationSpec{
				Kind:       AnnotationTextBox,
				Rect:       rect,
				Color:      st.color,
				FillColor:  st.fillColor,
				HasFill:    st.hasFill,
				FontSize:   st.fontSize,
				FontFamily: st.fontFamily,
				Contents:   text,
			}
			if id, err := e.AddAnnotation(e.v.docContext, st.page+1, spec); err == nil {
				e.armPendingCreate(st.page, id, spec)
			}
		}
	} else if text != st.origText {
		patch := AnnotationPatch{Contents: &text}
		if rect != st.rect {
			patch.Rect = &rect
		}
		e.addPendingOverlay(pendingOverlay{
			page:    st.page,
			annotID: st.annotID,
			annot: Annotation{
				ID: st.annotID, Page: st.page + 1, Kind: AnnotationTextBox,
				Rect: rect, Color: st.color, FillColor: st.fillColor, HasFill: st.hasFill,
				FontSize: st.fontSize, FontFamily: st.fontFamily, Contents: text,
			},
			targetRev: e.bumpPendingTargetRev(st.page),
		})
		if err := e.UpdateAnnotation(e.v.docContext, st.page+1, st.annotID, patch); err != nil {
			e.removePendingOverlay(st.page, st.annotID)
			e.dragBase = dragBaseFrame{}
		}
	} else {
		e.dragBase = dragBaseFrame{}
	}
	e.v.redraw()
}

func (e *Editor) commitInlineNote(st inlineTextEdit, text string) {
	if st.annotID == "" {
		if strings.TrimSpace(text) == "" {
			e.v.redraw()
			return
		}
		spec := AnnotationSpec{
			Kind: AnnotationNote, Rect: st.rect, Color: st.color, Contents: text,
		}
		if id, err := e.AddAnnotation(e.v.docContext, st.page+1, spec); err == nil {
			e.armPendingCreate(st.page, id, spec)
		}
	} else if text != st.origText {
		_ = e.UpdateAnnotation(e.v.docContext, st.page+1, st.annotID, AnnotationPatch{Contents: &text})
	}
	e.v.redraw()
}

const inlineTextBorder = float32(1.5)

func (e *Editor) inlineFontPx(page int, pageBounds ui.Rect) float32 {
	if e.inlineEdit.isNote {
		return 12
	}
	return max(float32(4), e.inlineEdit.fontSize*e.pageScale(page, pageBounds))
}

func (e *Editor) inlinePadPx(page int, pageBounds ui.Rect) float32 {
	if e.inlineEdit.isNote {
		return 6
	}
	// Mirror PDFium's 4pt FreeText padding scaled to DIPs so text inside the inline
	// TextArea starts at the exact same pixel position as the committed PDF annotation.
	return 4 * e.pageScale(page, pageBounds)
}

// inlineEditorBounds returns the exact placed bounds of the active inline
// TextArea in page-node local coordinates. For TextBox annotations it outsets
// by inlineTextBorder so the inner padding edge matches st.rect 1:1.
func (e *Editor) inlineEditorBounds(page int, pageBounds ui.Rect) ui.Rect {
	if e.inlineEdit.isNote {
		anchor := e.v.pageToViewRect(page, e.inlineEdit.rect, pageBounds)
		const popW, popH = float32(210), float32(84)
		w := min(popW, max(float32(80), pageBounds.W-8))
		h := min(popH, max(float32(48), pageBounds.H-8))
		return placeAdjacentPopover(anchor, pageBounds, w, h)
	}
	vr := e.v.pageToViewRect(page, e.inlineEdit.rect, pageBounds)
	fontPx := e.inlineFontPx(page, pageBounds)
	minH := max(float32(24), fontPx*1.5+2*e.inlinePadPx(page, pageBounds))
	x := vr.X - inlineTextBorder
	y := vr.Y - inlineTextBorder
	availW := max(float32(40), pageBounds.X+pageBounds.W-x)
	availH := max(float32(24), pageBounds.Y+pageBounds.H-y)
	w := min(max(vr.W+2*inlineTextBorder, min(float32(80), availW)), availW)
	h := min(max(vr.H+2*inlineTextBorder, min(minH+2*inlineTextBorder, availH)), availH)
	return ui.Rect{X: x, Y: y, W: w, H: h}
}

func placeAdjacentPopover(anchor, bounds ui.Rect, w, h float32) ui.Rect {
	x := anchor.X + anchor.W + 6
	if x+w > bounds.X+bounds.W-4 {
		x = max(bounds.X+4, anchor.X-w-6)
	}
	y := max(bounds.Y+4, min(anchor.Y, bounds.Y+bounds.H-h-4))
	return ui.Rect{X: x, Y: y, W: w, H: h}
}

func (e *Editor) detachInlineTextEl() {
	if e.inlineEdit.el != nil && e.inlineEdit.el.Valid() {
		e.inlineEdit.el.Remove()
	}
	e.inlineEdit.el = nil
}

func (e *Editor) reconcileInlineTextEditor(doc uint64, first, last int) {
	if !e.inlineEdit.active {
		e.detachInlineTextEl()
		return
	}
	page := e.inlineEdit.page
	if e.v.document != doc {
		e.cancelInlineText()
		return
	}
	if page < first || page > last {
		// Commit instead of leaving an off-screen active editor stealing input on other pages.
		e.commitInlineText()
		return
	}
	node := e.v.pageNodes[pageNodeKey{doc, page}]
	if node == nil || !node.el.Valid() {
		return
	}
	r := e.v.layout.page(page)
	if r.W <= 0 || r.H <= 0 {
		return
	}
	localBounds := ui.Rect{W: r.W, H: r.H}
	fontPx := e.inlineFontPx(page, localBounds)
	padPx := e.inlinePadPx(page, localBounds)

	needsRemount := e.inlineEdit.el == nil || !e.inlineEdit.el.Valid() ||
		e.inlineEdit.mountDoc != doc || e.inlineEdit.mountPage != page
	if needsRemount {
		e.detachInlineTextEl()
		e.mountInlineTextEl(node, doc, page, fontPx, padPx)
	} else if e.inlineEdit.mountPx != fontPx || e.inlineEdit.mountPad != padPx {
		// Update font size and padding directly on the retained element so resize/zoom
		// never destroys and remounts the TextArea (preserving IME composition and caret).
		e.inlineEdit.el.Style(s.FontSize(fontPx), s.Padding(padPx))
		e.inlineEdit.mountPx = fontPx
		e.inlineEdit.mountPad = padPx
	}
	vr := e.inlineEditorBounds(page, localBounds)
	e.inlineEdit.el.Place(vr.X, vr.Y, vr.W, vr.H)
	if e.inlineEdit.needsFocus {
		e.inlineEdit.needsFocus = false
		e.inlineEdit.el.Focus()
		if e.inlineEdit.annotID != "" {
			end := len(e.inlineEdit.signal.Peek())
			e.inlineEdit.el.SetTextSelection(end, end)
		}
	}
}

func (e *Editor) mountInlineTextEl(node *pageNode, doc uint64, page int, fontPx, padPx float32) {
	labels := e.v.options.Labels
	bg := s.Palette.Surface
	textColor := rgbaToStyleColor(e.inlineEdit.color)
	placeholder := cmp.Or(labels.TextPlaceholder, "Type text…")
	label := cmp.Or(labels.TextAnnotation, "Text annotation")
	if e.inlineEdit.isNote {
		bg = s.Palette.Surface
		textColor = s.Palette.Text
		placeholder = cmp.Or(labels.NotePlaceholder, "Write a note…")
		label = cmp.Or(labels.NoteAnnotation, "Note annotation")
	} else if e.inlineEdit.hasFill && e.inlineEdit.fillColor.A > 0 {
		bg = rgbaToStyleColor(e.inlineEdit.fillColor)
	}
	node.el.Children(func() {
		var ta *ui.TextAreaElement
		ta = ui.TextArea(e.inlineEdit.signal).
			Placeholder(placeholder).
			OnSubmit(e.commitInlineText)
		ta.Label(label).
			Style(
				s.Background(bg),
				s.TextColor(textColor),
				s.FontSize(fontPx),
				s.LineHeight(1.25),
				s.Padding(padPx),
				s.BorderWidth(inlineTextBorder),
				s.BorderColor(s.Palette.Accent),
				s.Radius(4),
			).
			OnFocus(func(focused bool) {
				if !e.inlineEdit.active || e.inlineEdit.el != ta {
					return
				}
				if focused {
					e.inlineEdit.hasFocused = true
				} else if e.inlineEdit.hasFocused {
					e.commitInlineText()
				}
			}).
			OnShortcut(0, ui.KeyEscape, e.cancelInlineText)
		e.inlineEdit.el = ta
	})
	e.inlineEdit.mountDoc = doc
	e.inlineEdit.mountPage = page
	e.inlineEdit.mountPx = fontPx
	e.inlineEdit.mountPad = padPx
	e.inlineEdit.hasFocused = false
}

func expandedTextBoxRect(r PageRect, text string, fontSize float32, pageSize pageSize) PageRect {
	if fontSize <= 0 {
		fontSize = 12
	}
	availW := max(fontSize, r.W-8)
	lines := 0
	for para := range strings.SplitSeq(text, "\n") {
		if para == "" {
			lines++
			continue
		}
		var lineW float32
		paraLines := 1
		for _, ch := range para {
			adv := fontSize * 0.56
			if ch >= 0x80 {
				adv = fontSize
			}
			if lineW > 0 && lineW+adv > availW {
				paraLines++
				lineW = adv
			} else {
				lineW += adv
			}
		}
		lines += paraLines
	}
	needH := float32(max(1, lines))*fontSize*1.25 + 8
	if needH > r.H {
		if pageSize.Height > 0 {
			needH = min(needH, max(r.H, pageSize.Height-r.Y))
		}
		r.H = needH
	}
	return r
}
