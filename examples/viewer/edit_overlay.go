package main

import (
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

type hostOverlayEdit struct {
	active     bool
	page       int
	kind       pdf.AnnotationKind
	annotID    pdf.AnnotationID
	origText   string
	rect       pdf.PageRect
	color      pdf.RGBA
	fillColor  pdf.RGBA
	hasFill    bool
	fontSize   float32
	fontFamily string
}

func (d *demo) beginOverlayEdit(req pdf.EditRequest) {
	prev := d.overlayEdit.Peek()
	prevField := d.overlayField
	d.commitOverlayEdit()
	ed := d.viewer.Editor()
	if ed == nil {
		return
	}
	ov := hostOverlayEdit{
		active:   true,
		page:     req.Page,
		kind:     req.Kind,
		rect:     req.Rect,
		color:    pdf.RGBA{R: 20, G: 20, B: 20, A: 255},
		fontSize: d.textFontSize.Peek(),
	}
	if idx := d.annotColorIdx.Peek(); idx > 0 && idx < len(editSwatches) {
		ov.color = editSwatches[idx].color
	}
	if req.Annotation != nil {
		a := *req.Annotation
		ov.annotID = a.ID
		ov.origText = a.Contents
		ov.rect = a.Rect
		if a.Color.A > 0 {
			ov.color = a.Color
		}
		ov.fillColor = a.FillColor
		ov.hasFill = a.HasFill
		if a.FontSize > 0 {
			ov.fontSize = a.FontSize
		}
		ov.fontFamily = a.FontFamily
		if a.Kind == pdf.AnnotationTextBox {
			ed.SetHiddenAnnotation(a.ID)
		}
	}
	d.overlayText.Set(ov.origText)
	d.overlayEdit.Set(ov)
	ui.Flush()
	// When switching directly between two overlays of the same kind, ui.Show
	// keeps the existing mounted TextArea instead of re-running its builder.
	if d.overlayField == nil && prev.active && prev.kind == req.Kind && prevField != nil && prevField.Valid() {
		d.overlayField = prevField
	}
	if d.overlayField != nil && d.overlayField.Valid() {
		d.overlayField.Focus()
		end := len(ov.origText)
		d.overlayField.SetTextSelection(end, end)
	}
}

func (d *demo) cancelOverlayEdit() {
	ov := d.overlayEdit.Peek()
	if !ov.active {
		return
	}
	d.overlayEdit.Set(hostOverlayEdit{})
	d.overlayField = nil
	if ed := d.viewer.Editor(); ed != nil {
		ed.SetHiddenAnnotation("")
	}
}

func (d *demo) commitOverlayEdit() {
	ov := d.overlayEdit.Peek()
	if !ov.active {
		return
	}
	d.overlayEdit.Set(hostOverlayEdit{})
	d.overlayField = nil
	ed := d.viewer.Editor()
	if ed == nil {
		return
	}
	ed.SetHiddenAnnotation("")
	text := strings.TrimRight(d.overlayText.Peek(), "\r\n")
	if ov.kind == pdf.AnnotationNote {
		if ov.annotID != "" && text != ov.origText {
			d.runEdit(ed.UpdateAnnotation(d.ctx, ov.page, ov.annotID, pdf.AnnotationPatch{Contents: &text}))
		}
		return
	}
	if ov.annotID == "" {
		if strings.TrimSpace(text) == "" {
			return
		}
		_, err := ed.AddAnnotation(d.ctx, ov.page, pdf.AnnotationSpec{
			Kind:      pdf.AnnotationTextBox,
			Rect:      ov.rect,
			Color:     ov.color,
			FillColor: ov.fillColor,
			HasFill:   ov.hasFill,
			FontSize:  ov.fontSize,
			Contents:  text,
		})
		d.runEdit(err)
		return
	}
	if text != ov.origText {
		d.runEdit(ed.UpdateAnnotation(d.ctx, ov.page, ov.annotID, pdf.AnnotationPatch{Contents: &text}))
	}
}

func (d *demo) viewOverlay() {
	ui.Show(func() bool {
		ov := d.overlayEdit.Get()
		return ov.active && ov.kind == pdf.AnnotationNote
	}, d.viewNoteOverlay)
	ui.Show(func() bool {
		ov := d.overlayEdit.Get()
		return ov.active && ov.kind == pdf.AnnotationTextBox
	}, d.viewTextBoxOverlay)
}

func (d *demo) viewTextBoxOverlay() {
	const border = float32(1.5)
	rectOf := func() (hostOverlayEdit, ui.Rect, float32) {
		ov := d.overlayEdit.Get()
		vr, sc, ok := d.viewer.PageRectToOverlay(ov.page, ov.rect)
		if !ok {
			return ov, ui.Rect{}, 1
		}
		return ov, vr, sc
	}
	var focusedOnce bool
	ta := ui.TextArea(d.overlayText).
		Placeholder("Type text…").
		OnSubmit(d.commitOverlayEdit)
	ta.Label("Text annotation").
		Style(
			s.Position(s.Absolute),
			s.MinWidth(0), s.MinHeight(0),
			s.Left(func() float32 { _, vr, _ := rectOf(); return vr.X - border }),
			s.Top(func() float32 { _, vr, _ := rectOf(); return vr.Y - border }),
			s.Width(func() float32 { _, vr, _ := rectOf(); return max(vr.W+2*border, 80) }),
			s.Height(func() float32 {
				ov, vr, sc := rectOf()
				fontPx := max(float32(4), ov.fontSize*sc)
				return max(vr.H+2*border, fontPx*1.5+8*sc+2*border)
			}),
			s.Background(func() s.Color {
				ov := d.overlayEdit.Get()
				if ov.hasFill && ov.fillColor.A > 0 {
					return s.RGBA(ov.fillColor.R, ov.fillColor.G, ov.fillColor.B, float32(ov.fillColor.A)/255)
				}
				return s.Palette.Surface
			}),
			s.TextColor(func() s.Color {
				ov := d.overlayEdit.Get()
				return s.RGBA(ov.color.R, ov.color.G, ov.color.B, float32(ov.color.A)/255)
			}),
			s.Font(func() string {
				ov := d.overlayEdit.Get()
				if ov.fontFamily != "" || hasNonASCII(d.overlayText.Get()) {
					if fam := systemCJKFontFamily(); fam != "" {
						return fam
					}
					if ov.fontFamily != "" {
						return ov.fontFamily
					}
				}
				return "Helvetica"
			}),
			s.FontSize(func() float32 { ov, _, sc := rectOf(); return max(float32(4), ov.fontSize*sc) }),
			s.LineHeight(1.25),
			s.Padding(func() float32 { _, _, sc := rectOf(); return 4 * sc }),
			s.BorderWidth(border),
			s.BorderColor(s.Palette.Accent),
			s.Radius(4),
		).
		OnFocus(func(focused bool) {
			if focused {
				focusedOnce = true
			} else if focusedOnce && d.overlayEdit.Peek().active {
				d.commitOverlayEdit()
			}
		}).
		OnShortcut(0, ui.KeyEscape, d.cancelOverlayEdit)
	d.overlayField = ta
}

func (d *demo) viewNoteOverlay() {
	const popoverW = float32(220)
	c := ui.Current()
	rectOf := func() (hostOverlayEdit, ui.Rect) {
		ov := d.overlayEdit.Get()
		vr, _, ok := d.viewer.PageRectToOverlay(ov.page, ov.rect)
		if !ok {
			return ov, ui.Rect{}
		}
		return ov, vr
	}
	ui.Column().
		Style(
			s.Position(s.Absolute),
			s.Left(func() float32 {
				_, vr := rectOf()
				availW := c.Size().Get().Width
				if !d.preview.Get() && d.showOutline.Get() {
					availW -= d.outlineWidth.Get()
				}
				// Flip to the left of the note icon when placing it to the right would
				// overflow the visible canvas width and enough room exists on the left.
				if vr.X >= popoverW+16 && vr.X+vr.W+8+popoverW > max(float32(320), availW-8) {
					return vr.X - popoverW - 8
				}
				return max(float32(8), vr.X+vr.W+8)
			}),
			s.Top(func() float32 { _, vr := rectOf(); return max(float32(8), vr.Y) }),
			s.Width(popoverW),
			s.Gap(6), s.Padding(8), s.Radius(8),
			s.Background(s.Palette.Surface),
			s.BorderWidth(1), s.BorderColor(s.Palette.Border),
			s.Shadow(s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(0, 0, 0, 0.16)}),
		).
		Children(func() {
			ta := ui.TextArea(d.overlayText).
				Placeholder("Add note…").
				OnSubmit(d.commitOverlayEdit)
			ta.Label("Note annotation").
				Style(s.Width(s.Fill), s.Height(76), s.Padding(6), s.FontSize(12), s.LineHeight(1.35)).
				OnShortcut(0, ui.KeyEscape, d.cancelOverlayEdit)
			d.overlayField = ta
			ui.Row().Style(s.Justify(s.End), s.Gap(6)).Children(func() {
				ui.Button("Cancel").Style(s.Height(24), s.PaddingX(8), s.FontSize(12)).
					OnClick(d.cancelOverlayEdit)
				ui.PrimaryButton("Save").Style(s.Height(24), s.PaddingX(10), s.FontSize(12)).
					OnClick(d.commitOverlayEdit)
			})
		})
}
