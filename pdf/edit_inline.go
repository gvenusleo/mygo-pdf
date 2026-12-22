package pdf

import (
	"cmp"
	"math"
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
	needsFocus bool
}

func (e *Editor) beginInlineTextNew(page int, r PageRect) {
	e.commitInlineText()
	size := e.v.layout.Geometry.Size(page)
	if r.W < 40 {
		r.W = 180
	}
	if r.H < 24 {
		r.H = 36
	}
	if size.Width > 0 {
		r.X = max(0, min(r.X, max(0, size.Width-r.W)))
		r.W = min(r.W, size.Width-r.X)
	}
	if size.Height > 0 {
		r.Y = max(0, min(r.Y, max(0, size.Height-r.H)))
		r.H = min(r.H, size.Height-r.Y)
	}
	e.tool = ToolSelect
	e.selected = ""
	e.inlineEdit = inlineTextEdit{
		active:     true,
		page:       page,
		rect:       r,
		color:      e.effectiveColor(ToolTextBox),
		fillColor:  e.style.FillColor,
		hasFill:    e.style.HasFill,
		fontSize:   max(float32(12), e.style.FontSize),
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
		fontSize = max(float32(12), e.style.FontSize)
	}
	e.selected = a.ID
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
	e.selected = ""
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
	e.selected = a.ID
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
	rect := expandedTextBoxRect(st.rect, text, st.fontSize)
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
		e.pendingOverlay = pendingOverlay{
			active:  true,
			page:    st.page,
			annotID: st.annotID,
			annot: Annotation{
				ID: st.annotID, Page: st.page + 1, Kind: AnnotationTextBox,
				Rect: rect, Color: st.color, FillColor: st.fillColor, HasFill: st.hasFill,
				FontSize: st.fontSize, FontFamily: st.fontFamily, Contents: text,
			},
			targetRev: e.v.pageRevision(st.page) + 1,
		}
		_ = e.UpdateAnnotation(e.v.docContext, st.page+1, st.annotID, patch)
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

func (e *Editor) inlineEditorBounds(page int, pageBounds ui.Rect) ui.Rect {
	if !e.inlineEdit.isNote {
		return e.v.pageToViewRect(page, e.inlineEdit.rect, pageBounds)
	}
	anchor := e.v.pageToViewRect(page, e.inlineEdit.rect, pageBounds)
	const popW, popH = float32(210), float32(84)
	x := anchor.X + anchor.W + 6
	if x+popW > pageBounds.W-4 {
		x = max(4, anchor.X-popW-6)
	}
	y := max(4, min(anchor.Y, pageBounds.H-popH-4))
	return ui.Rect{X: x, Y: y, W: min(popW, max(80, pageBounds.W-8)), H: popH}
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
	fontPx := max(float32(10), e.inlineEdit.fontSize*e.pageScale(page, r))
	if e.inlineEdit.isNote {
		fontPx = 12
	}

	needsRemount := e.inlineEdit.el == nil || !e.inlineEdit.el.Valid() ||
		e.inlineEdit.mountDoc != doc || e.inlineEdit.mountPage != page ||
		math.Abs(float64(e.inlineEdit.mountPx-fontPx)) > 0.5
	if needsRemount {
		wasFocused := e.inlineEdit.el != nil && e.inlineEdit.el.Valid() && e.inlineEdit.el.Focused()
		e.detachInlineTextEl()
		e.mountInlineTextEl(node, doc, page, fontPx)
		if wasFocused {
			e.inlineEdit.needsFocus = true
		}
	}
	vr := e.inlineEditorBounds(page, ui.Rect{W: r.W, H: r.H})
	minH := max(float32(28), fontPx*1.8+10)
	e.inlineEdit.el.Place(vr.X, vr.Y, max(float32(80), vr.W), max(minH, vr.H))
	if e.inlineEdit.needsFocus {
		e.inlineEdit.needsFocus = false
		e.inlineEdit.el.Focus()
		if e.inlineEdit.annotID != "" {
			end := len(e.inlineEdit.signal.Peek())
			e.inlineEdit.el.SetTextSelection(end, end)
		}
	}
}

func (e *Editor) mountInlineTextEl(node *pageNode, doc uint64, page int, fontPx float32) {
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
		ta := ui.TextArea(e.inlineEdit.signal).
			Placeholder(placeholder).
			OnSubmit(e.commitInlineText)
		ta.Label(label).
			Style(
				s.Background(bg),
				s.TextColor(textColor),
				s.FontSize(fontPx),
				s.Padding(6),
				s.BorderWidth(1.5),
				s.BorderColor(s.Palette.Accent),
				s.Radius(4),
			).
			OnShortcut(0, ui.KeyEscape, e.cancelInlineText)
		e.inlineEdit.el = ta
	})
	e.inlineEdit.mountDoc = doc
	e.inlineEdit.mountPage = page
	e.inlineEdit.mountPx = fontPx
}

func expandedTextBoxRect(r PageRect, text string, fontSize float32) PageRect {
	lines := strings.Count(text, "\n") + 1
	needH := float32(lines)*fontSize*1.25 + 10
	if needH > r.H {
		r.H = needH
	}
	return r
}
