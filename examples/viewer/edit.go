package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

type editToolItem struct {
	label string
	tool  pdf.Tool
}

var editTools = []editToolItem{
	{"Select", pdf.ToolSelect},
	{"Highlight", pdf.ToolHighlight},
	{"Underline", pdf.ToolUnderline},
	{"Strike", pdf.ToolStrikeout},
	{"Note", pdf.ToolNote},
	{"Ink", pdf.ToolInk},
	{"Line", pdf.ToolLine},
	{"Rect", pdf.ToolRect},
	{"Circle", pdf.ToolCircle},
	{"Arrow", pdf.ToolArrow},
	{"Text", pdf.ToolTextBox},
	{"Crop", pdf.ToolCrop},
}

type colorSwatch struct {
	label string
	color pdf.RGBA
}

var editSwatches = []colorSwatch{
	{"Auto", pdf.RGBA{}},
	{"Red", pdf.RGBA{R: 220, G: 38, B: 38, A: 255}},
	{"Blue", pdf.RGBA{R: 37, G: 99, B: 235, A: 255}},
	{"Green", pdf.RGBA{R: 22, G: 163, B: 74, A: 255}},
	{"Yellow", pdf.RGBA{R: 245, G: 190, B: 10, A: 255}},
	{"Ink", pdf.RGBA{R: 20, G: 20, B: 20, A: 255}},
}

var (
	strokeWidthPresets = []float32{1, 2, 3, 5}
	fontSizePresets    = []float32{12, 14, 18, 24}
)

func (d *demo) editVisibilityChanged() {
	if !d.showEdit.Peek() {
		d.cancelOverlayEdit()
		if ed := d.viewer.Editor(); ed != nil {
			ed.SetTool(pdf.ToolSelect)
		}
	}
}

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
				ov, vr := rectOf()
				// Flip to the left of the note icon when placed on the right side
				// so the popover stays inside the scrollable page canvas.
				if ov.rect.X >= 280 && vr.X >= popoverW+16 {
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

func (d *demo) runEdit(err error) {
	if err != nil {
		d.readErr.Set(err)
		return
	}
	if d.readErr.Peek() != nil {
		d.readErr.Set(nil)
	}
}

func (d *demo) editBar() {
	ui.Toolbar(func() {
		ed := d.viewer.Editor()
		disabled := func() bool {
			st := d.status.Get()
			return ed == nil || st.PageCount == 0 || st.Loading
		}
		for _, item := range editTools {
			active := func() bool { return d.status.Get().Edit.Tool == item.tool }
			toolDisabled := func() bool {
				if disabled() {
					return true
				}
				edSt := d.status.Get().Edit
				switch item.tool {
				case pdf.ToolSelect:
					return false
				case pdf.ToolCrop:
					return !edSt.CanModify
				default:
					return !edSt.CanAnnotate
				}
			}
			ui.Button(item.label).
				Style(
					s.Height(controlSize-2), s.PaddingX(7), s.FontSize(12),
					s.When(active, s.Background(s.Palette.SurfacePressed)),
				).
				Disabled(toolDisabled).
				OnClick(func() { d.selectEditTool(ed, item.tool) })
		}
		imgActive := func() bool { return d.status.Get().Edit.Tool == pdf.ToolImage }
		ui.Button("Image…").
			Style(
				s.Height(controlSize-2), s.PaddingX(7), s.FontSize(12),
				s.When(imgActive, s.Background(s.Palette.SurfacePressed)),
			).
			Disabled(func() bool { return disabled() || !d.status.Get().Edit.CanAnnotate }).
			OnClick(d.pickImageToPlace)
		ui.Spacer()
		d.colorSwatches(ed, disabled)
		ui.Button("Undo").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			Disabled(func() bool { return disabled() || !d.status.Get().Edit.CanUndo }).
			OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.Undo(d.ctx)) })
		ui.Button("Redo").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			Disabled(func() bool { return disabled() || !d.status.Get().Edit.CanRedo }).
			OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.Redo(d.ctx)) })
		ui.MenuButton("Pages", d.pagesMenu).Style(s.Height(controlSize-2), s.FontSize(12)).
			Disabled(disabled)
	}).Label("Editing tools").Style(s.Width(s.Fill), s.Wrap(true), s.Gap(4), s.Padding(0, chromeInset, 6))
}

func (d *demo) colorSwatches(ed *pdf.Editor, disabled func() bool) {
	ui.Row().Style(s.Align(s.Center), s.Gap(4), s.PaddingX(4)).Children(func() {
		for idx, sw := range editSwatches {
			active := func() bool { return d.annotColorIdx.Get() == idx }
			ui.Button("").Label("Color "+sw.label).Tooltip("Color: "+sw.label).
				Style(
					s.Width(20), s.Height(20), s.Padding(0), s.Radius(10),
					s.When(active, s.BorderWidth(2), s.BorderColor(s.Palette.Accent)),
				).
				Disabled(disabled).
				OnClick(func() { d.applyColorSwatch(ed, idx) }).
				Children(func() {
					ui.Box().Style(s.Width(12), s.Height(12), s.Radius(6)).PassThrough(true).AccessHidden(true).
						Draw(func(p *ui.Painter, r ui.Rect) {
							if sw.color.A == 0 {
								p.Border(r, s.Palette.TextMuted, 1.5, 6)
								p.StrokePolyline([][2]float32{{r.X + 2.5, r.Y + 9.5}, {r.X + 9.5, r.Y + 2.5}}, 1.4, s.Palette.TextMuted)
								return
							}
							p.Fill(r, s.RGB(sw.color.R, sw.color.G, sw.color.B), 6)
						})
				})
		}
	})
}

func (d *demo) applyColorSwatch(ed *pdf.Editor, idx int) {
	if ed == nil || idx < 0 || idx >= len(editSwatches) {
		return
	}
	d.annotColorIdx.Set(idx)
	st := ed.ToolStyle()
	st.Color = toolSwatchColor(d.status.Peek().Edit.Tool, editSwatches[idx].color)
	ed.SetToolStyle(st)
	sel := d.selectedAnnot.Peek()
	if sel.ID != "" && sel.Page > 0 {
		if c := annotSwatchColor(sel.Kind, editSwatches[idx].color); c.A > 0 {
			d.runEdit(ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{Color: &c}))
		}
	}
}

func toolSwatchColor(tool pdf.Tool, c pdf.RGBA) pdf.RGBA {
	if c.A > 0 && tool == pdf.ToolHighlight {
		c.A = 128
	}
	return c
}

func annotSwatchColor(kind pdf.AnnotationKind, c pdf.RGBA) pdf.RGBA {
	if c.A > 0 && kind == pdf.AnnotationHighlight {
		c.A = 128
	}
	return c
}

func (d *demo) selectEditTool(ed *pdf.Editor, tool pdf.Tool) {
	if ed == nil {
		return
	}
	if d.status.Peek().HasSelection {
		if mk, ok := toolMarkupKind(tool); ok {
			var c pdf.RGBA
			if idx := d.annotColorIdx.Peek(); idx > 0 && idx < len(editSwatches) {
				c = editSwatches[idx].color
				if mk == pdf.MarkupHighlight {
					c.A = 128
				}
			}
			if _, err := ed.HighlightSelection(d.ctx, mk, c); err == nil {
				d.runEdit(nil)
				return
			}
		}
	}
	st := ed.ToolStyle()
	if idx := d.annotColorIdx.Peek(); idx >= 0 && idx < len(editSwatches) {
		st.Color = toolSwatchColor(tool, editSwatches[idx].color)
		ed.SetToolStyle(st)
	}
	ed.SetTool(tool)
}

func toolMarkupKind(tool pdf.Tool) (pdf.MarkupKind, bool) {
	switch tool {
	case pdf.ToolHighlight:
		return pdf.MarkupHighlight, true
	case pdf.ToolUnderline:
		return pdf.MarkupUnderline, true
	case pdf.ToolStrikeout:
		return pdf.MarkupStrikeout, true
	default:
		return 0, false
	}
}

func (d *demo) pickImageToPlace() {
	ed := d.viewer.Editor()
	if ed == nil {
		return
	}
	window := d.window
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: window, Title: "Insert Image or Signature",
			Filters: []mygo.FileFilter{{Name: "Images", Extensions: []string{"png", "jpg", "jpeg"}}},
		})
		if err != nil || len(paths) == 0 {
			if err != nil {
				window.Update(func() { d.readErr.Set(err) })
			}
			return
		}
		data, err := os.ReadFile(paths[0])
		window.Update(func() {
			if d.ctx.Err() != nil {
				return
			}
			if err != nil {
				d.readErr.Set(err)
				return
			}
			d.runEdit(ed.SetPendingImage(pdf.ImageInsertSpec{Data: data}))
		})
	}()
}

func (d *demo) floatingAnnotBar() {
	ui.Row().
		PassThrough(true).
		Style(
			s.Position(s.Absolute), s.Left(12), s.Right(12), s.Bottom(16), s.ZIndex(10),
			s.Justify(s.Center), s.Align(s.Center),
		).
		Children(func() {
			ui.Toolbar(func() {
				ed := d.viewer.Editor()
				ui.Show(func() bool { return d.status.Get().Edit.HasPendingCrop }, func() {
					ui.Text("Adjust crop area").
						Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.PaddingX(6))
					ui.PrimaryButton("Apply crop").Style(s.Height(controlSize-2), s.PaddingX(10), s.FontSize(12)).
						OnClick(func() {
							if ed != nil {
								d.runEdit(ed.ApplyCrop(d.ctx))
							}
						})
					ui.Button("Cancel").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
						OnClick(func() {
							if ed != nil {
								ed.SetTool(pdf.ToolSelect)
							}
						})
				}, func() {
					ui.Show(func() bool { return d.status.Get().Edit.HasPendingImage }, func() {
						ui.Text("Click or drag on a page to place image").
							Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.PaddingX(6))
						ui.Button("Cancel").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
							OnClick(func() {
								if ed != nil {
									ed.SetTool(pdf.ToolSelect)
								}
							})
					}, func() {
						d.selectedAnnotControls(ed)
					})
				})
			}).Label("Selected annotation").
				Style(
					s.Gap(6), s.Padding(6, 10), s.Radius(10),
					s.Background(s.Palette.Surface),
					s.BorderWidth(1), s.BorderColor(s.Palette.Border),
					s.Shadow(s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(0, 0, 0, 0.14)}),
				)
		})
}

func (d *demo) selectedAnnotControls(ed *pdf.Editor) {
	ui.Text(func() string { return annotKindLabel(d.selectedAnnot.Get().Kind) }).
		Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted), s.PaddingX(4))
	ui.Show(func() bool {
		sel := d.selectedAnnot.Get()
		return sel.Kind == pdf.AnnotationNote || (sel.Kind == pdf.AnnotationTextBox && !strings.Contains(sel.Contents, "\n"))
	}, func() {
		d.annotField = ui.TextInput(d.annotText).Placeholder("Annotation text").
			OnSubmit(d.applyAnnotText)
		d.annotField.Label("Annotation text").
			Style(s.Width(200), s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12))
		ui.Button("Apply").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			OnClick(d.applyAnnotText)
	})
	ui.Show(func() bool {
		sel := d.selectedAnnot.Get()
		return sel.Kind == pdf.AnnotationTextBox && strings.Contains(sel.Contents, "\n")
	}, func() {
		ui.Text("Double-click box to edit text").
			Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.PaddingX(4))
	})
	ui.Show(func() bool { return d.selectedAnnot.Get().Kind == pdf.AnnotationTextBox }, func() {
		d.fontSizeButtons(ed)
	})
	ui.Show(func() bool {
		k := d.selectedAnnot.Get().Kind
		return k == pdf.AnnotationInk || k == pdf.AnnotationLine ||
			k == pdf.AnnotationRect || k == pdf.AnnotationCircle || k == pdf.AnnotationArrow
	}, func() {
		d.strokeWidthButtons(ed)
	})
	ui.Show(func() bool {
		k := d.selectedAnnot.Get().Kind
		return k == pdf.AnnotationRect || k == pdf.AnnotationCircle
	}, func() {
		hasFill := func() bool { return d.selectedAnnot.Get().HasFill }
		ui.Button("Fill").
			Style(
				s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12),
				s.When(hasFill, s.Background(s.Palette.SurfacePressed)),
			).
			OnClick(func() { d.toggleShapeFill(ed) })
	})
	ui.Button("Duplicate").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
		Disabled(func() bool { return !d.status.Get().Edit.CanAnnotate }).
		OnClick(func() {
			if ed != nil {
				_, err := ed.DuplicateSelected(d.ctx)
				d.runEdit(err)
			}
		})
	ui.Button("Delete").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
		Disabled(func() bool { return !d.status.Get().Edit.CanAnnotate }).
		OnClick(func() {
			if ed != nil {
				d.runEdit(ed.DeleteSelected(d.ctx))
			}
		})
}

func (d *demo) strokeWidthButtons(ed *pdf.Editor) {
	for _, w := range strokeWidthPresets {
		active := func() bool {
			cur := d.selectedAnnot.Get().StrokeWidth
			return cur >= w-0.4 && cur <= w+0.4
		}
		ui.Button(fmt.Sprintf("%.0fpt", w)).
			Style(
				s.Height(controlSize-2), s.PaddingX(6), s.FontSize(12),
				s.When(active, s.Background(s.Palette.SurfacePressed)),
			).
			OnClick(func() {
				if ed == nil {
					return
				}
				st := ed.ToolStyle()
				st.StrokeWidth = w
				ed.SetToolStyle(st)
				if sel := d.selectedAnnot.Peek(); sel.ID != "" && sel.Page > 0 {
					ww := w
					d.runEdit(ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{StrokeWidth: &ww}))
				}
			})
	}
}

func (d *demo) fontSizeButtons(ed *pdf.Editor) {
	for _, sz := range fontSizePresets {
		active := func() bool {
			cur := d.selectedAnnot.Get().FontSize
			return cur >= sz-0.5 && cur <= sz+0.5
		}
		ui.Button(fmt.Sprintf("%.0f", sz)).
			Style(
				s.Height(controlSize-2), s.PaddingX(6), s.FontSize(12),
				s.When(active, s.Background(s.Palette.SurfacePressed)),
			).
			OnClick(func() {
				d.textFontSize.Set(sz)
				if ed == nil {
					return
				}
				if sel := d.selectedAnnot.Peek(); sel.ID != "" && sel.Page > 0 {
					fs := sz
					d.runEdit(ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{FontSize: &fs}))
				}
			})
	}
}

func (d *demo) toggleShapeFill(ed *pdf.Editor) {
	sel := d.selectedAnnot.Peek()
	if ed == nil || sel.ID == "" || sel.Page <= 0 {
		return
	}
	next := !sel.HasFill
	fill := sel.Color
	if fill.A == 0 {
		fill = pdf.RGBA{R: 37, G: 99, B: 235, A: 255}
	}
	fill.A = 64
	d.runEdit(ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{HasFill: &next, FillColor: &fill}))
}

func (d *demo) applyAnnotText() {
	ed := d.viewer.Editor()
	sel := d.selectedAnnot.Peek()
	if ed == nil || sel.ID == "" || sel.Page <= 0 {
		return
	}
	text := d.annotText.Peek()
	d.runEdit(ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{Contents: &text}))
}

func (d *demo) syncSelectedAnnotation(_ pdf.State) {
	ed := d.viewer.Editor()
	if ed == nil {
		d.selectedAnnot.Set(pdf.Annotation{})
		return
	}
	a, ok := ed.SelectedAnnotation()
	if !ok {
		d.selectedAnnot.Set(pdf.Annotation{})
		return
	}
	prev := d.selectedAnnot.Peek()
	d.selectedAnnot.Set(a)
	if prev.ID != a.ID {
		d.annotText.Set(a.Contents)
		if idx := matchColorSwatch(a.Color); idx >= 0 {
			d.annotColorIdx.Set(idx)
		}
	} else if prev.Contents != a.Contents && (d.annotField == nil || !d.annotField.Focused()) {
		d.annotText.Set(a.Contents)
	}
}

func (d *demo) contextMenu(m *ui.Menu) {
	st := d.viewer.State()
	gen := st.DisplayedGeneration
	valid := func() bool { return d.viewer.State().DisplayedGeneration == gen }
	ed := d.viewer.Editor()
	m.Item("Copy").Shortcut(ui.Cmd, ui.KeyC).Disabled(!st.HasSelection).OnClick(func() {
		if valid() {
			d.viewer.CopySelection()
		}
	})
	if ed != nil && st.Edit.CanAnnotate {
		if st.HasSelection {
			m.Separator()
			m.Item("Highlight").OnClick(func() {
				if !valid() {
					return
				}
				_, err := ed.HighlightSelection(d.ctx, pdf.MarkupHighlight, pdf.RGBA{})
				d.runEdit(err)
			})
			m.Item("Underline").OnClick(func() {
				if !valid() {
					return
				}
				_, err := ed.HighlightSelection(d.ctx, pdf.MarkupUnderline, pdf.RGBA{})
				d.runEdit(err)
			})
			m.Item("Strikeout").OnClick(func() {
				if !valid() {
					return
				}
				_, err := ed.HighlightSelection(d.ctx, pdf.MarkupStrikeout, pdf.RGBA{})
				d.runEdit(err)
			})
		}
		if st.Edit.Selected != "" {
			m.Separator()
			m.Item("Duplicate annotation").OnClick(func() {
				if !valid() {
					return
				}
				_, err := ed.DuplicateSelected(d.ctx)
				d.runEdit(err)
			})
			m.Item("Delete annotation").OnClick(func() {
				if !valid() {
					return
				}
				d.runEdit(ed.DeleteSelected(d.ctx))
			})
		}
	}
	m.Separator()
	m.Item("Zoom in").Disabled(st.Zoom >= st.MaxZoom).OnClick(func() {
		if valid() {
			d.viewer.SetZoom(st.Zoom * 1.25)
		}
	})
	m.Item("Zoom out").Disabled(st.Zoom <= st.MinZoom).OnClick(func() {
		if valid() {
			d.viewer.SetZoom(st.Zoom / 1.25)
		}
	})
	m.Item("Fit width").Disabled(st.Zoom == 1 && st.Fit == pdf.FitWidth).OnClick(func() {
		if valid() {
			d.viewer.SetFit(pdf.FitWidth)
		}
	})
	m.Item("Fit page").Disabled(st.Zoom == 1 && st.Fit == pdf.FitPage).OnClick(func() {
		if valid() {
			d.viewer.SetFit(pdf.FitPage)
		}
	})
}

func matchColorSwatch(c pdf.RGBA) int {
	if c.A == 0 {
		return -1
	}
	for i := 1; i < len(editSwatches); i++ {
		sw := editSwatches[i].color
		if sw.R == c.R && sw.G == c.G && sw.B == c.B {
			return i
		}
	}
	return -1
}

func (d *demo) textFieldFocused() bool {
	if ed := d.viewer.Editor(); ed != nil && ed.EditingText() {
		return true
	}
	return (d.pageField != nil && d.pageField.Focused()) ||
		(d.findField != nil && d.findField.Focused()) ||
		(d.passwordField != nil && d.passwordField.Focused()) ||
		(d.annotField != nil && d.annotField.Focused()) ||
		(d.overlayField != nil && d.overlayField.Focused())
}

func (d *demo) undoShortcut() {
	st := d.status.Peek().Edit
	if d.textFieldFocused() || st.Dragging || !st.CanUndo {
		return
	}
	if ed := d.viewer.Editor(); ed != nil {
		d.cancelOverlayEdit()
		d.runEdit(ed.Undo(d.ctx))
	}
}

func (d *demo) redoShortcut() {
	st := d.status.Peek().Edit
	if d.textFieldFocused() || st.Dragging || !st.CanRedo {
		return
	}
	if ed := d.viewer.Editor(); ed != nil {
		d.cancelOverlayEdit()
		d.runEdit(ed.Redo(d.ctx))
	}
}

func annotKindLabel(k pdf.AnnotationKind) string {
	switch k {
	case pdf.AnnotationHighlight:
		return "Highlight"
	case pdf.AnnotationUnderline:
		return "Underline"
	case pdf.AnnotationStrikeout:
		return "Strikeout"
	case pdf.AnnotationNote:
		return "Note"
	case pdf.AnnotationInk:
		return "Ink"
	case pdf.AnnotationLine:
		return "Line"
	case pdf.AnnotationRect:
		return "Rectangle"
	case pdf.AnnotationCircle:
		return "Circle"
	case pdf.AnnotationArrow:
		return "Arrow"
	case pdf.AnnotationTextBox:
		return "Text box"
	case pdf.AnnotationImage:
		return "Image"
	default:
		return "Annotation"
	}
}

func (d *demo) pagesMenu(menu *ui.Menu) {
	ed := d.viewer.Editor()
	st := d.status.Peek()
	if ed == nil || st.Page == 0 {
		return
	}
	page := st.Page
	canAssemble := st.Edit.CanAssemble
	canModify := st.Edit.CanModify
	menu.Item("Rotate page 90° CW").Disabled(!canAssemble).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.RotatePages(d.ctx, []int{page}, 1)) })
	menu.Item("Reset page crop").Disabled(!canModify).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.ResetCrop(d.ctx, []int{page})) })
	menu.Separator()
	menu.Item("Insert blank page after").Disabled(!canAssemble).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.InsertBlankPage(d.ctx, page, pdf.PageSize{})) })
	menu.Item("Import PDF after…").Disabled(!canAssemble).OnClick(func() { d.cancelOverlayEdit(); d.importAfter(page) })
	menu.Item("Move page up").Disabled(!canAssemble || page <= 1).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.MovePages(d.ctx, []int{page}, page-1)) })
	menu.Item("Move page down").Disabled(!canAssemble || page >= st.PageCount).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.MovePages(d.ctx, []int{page}, page+1)) })
	menu.Item("Delete page").Disabled(!canAssemble || st.PageCount <= 1).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.DeletePages(d.ctx, []int{page})) })
	menu.Separator()
	menu.Item("Flatten page").Disabled(!canModify).OnClick(func() { d.cancelOverlayEdit(); d.runEdit(ed.FlattenPage(d.ctx, page, pdf.FlattenDisplay)) })
	menu.Item("Export current page…").OnClick(func() { d.exportPage(page) })
}

func (d *demo) importAfter(afterPage int) {
	ed := d.viewer.Editor()
	if ed == nil {
		return
	}
	window := d.window
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: window, Title: "Import PDF Pages",
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		if err != nil || len(paths) == 0 {
			if err != nil {
				window.Update(func() { d.readErr.Set(err) })
			}
			return
		}
		data, err := os.ReadFile(paths[0])
		window.Update(func() {
			if d.ctx.Err() != nil {
				return
			}
			if err != nil {
				d.readErr.Set(err)
				return
			}
			d.runEdit(ed.ImportPages(d.ctx, data, "", nil, afterPage))
		})
	}()
}

func (d *demo) save() {
	ed := d.viewer.Editor()
	if ed == nil || d.saving || d.status.Peek().PageCount == 0 {
		return
	}
	if target := d.path.Peek(); target != "" {
		d.saving = true
		d.commitSaveToPath(ed, target)
		return
	}
	d.saveAs()
}

func (d *demo) saveAs() {
	ed := d.viewer.Editor()
	if ed == nil || d.saving || d.status.Peek().PageCount == 0 {
		return
	}
	d.saving = true
	window := d.window
	defaultPath := d.path.Peek()
	if defaultPath == "" {
		defaultPath = d.displayedName.Peek()
	}
	if defaultPath == "" {
		defaultPath = "edited.pdf"
	}
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Save PDF", DefaultPath: defaultPath,
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		window.Update(func() {
			if d.ctx.Err() != nil || err != nil || target == "" {
				d.saving = false
				if err != nil {
					d.readErr.Set(err)
				}
				return
			}
			d.commitSaveToPath(ed, target)
		})
	}()
}

func (d *demo) commitSaveToPath(ed *pdf.Editor, target string) {
	saveDocGen := d.status.Peek().DisplayedGeneration
	openPath := d.path.Peek()
	hasOpenLease := d.openClosed != nil && openPath != ""
	window := d.window

	go func() {
		realTarget, mode, tmp, err := prepareAtomicTempFile(target)
		if err != nil {
			window.Update(func() {
				d.saving = false
				d.readErr.Set(err)
			})
			return
		}
		overwritingOpen := hasOpenLease && sameFilePath(realTarget, openPath)
		window.Update(func() {
			if d.ctx.Err() != nil || d.status.Peek().DisplayedGeneration != saveDocGen {
				d.saving = false
				go cleanupTempFile(tmp)
				return
			}
			var saveReq uint64
			saveReq = ed.Save(d.ctx, tmp, pdf.SaveOptions{}, func(saveErr error) {
				if saveErr != nil {
					d.saving = false
					d.readErr.Set(saveErr)
					go cleanupTempFile(tmp)
					return
				}
				go d.finalizeAtomicSave(ed, tmp, realTarget, target, mode, saveDocGen, saveReq, overwritingOpen)
			})
			if saveReq == 0 {
				d.saving = false
				go cleanupTempFile(tmp)
			}
		})
	}()
}

func (d *demo) finalizeAtomicSave(
	ed *pdf.Editor, tmp *os.File, realTarget, displayTarget string,
	mode fs.FileMode, saveDocGen, saveReq uint64, overwritingOpen bool,
) {
	tmpPath := tmp.Name()
	if err := syncAndCloseTempFile(tmp, mode); err != nil {
		d.window.Update(func() {
			d.saving = false
			d.readErr.Set(err)
		})
		return
	}
	if overwritingOpen {
		if err := d.detachOpenFileForReplace(tmpPath, saveDocGen); err != nil {
			_ = os.Remove(tmpPath)
			d.window.Update(func() {
				d.saving = false
				if d.ctx.Err() == nil {
					d.readErr.Set(err)
				}
			})
			return
		}
	}
	renameErr := os.Rename(tmpPath, realTarget)
	if renameErr != nil {
		_ = os.Remove(tmpPath)
	}
	d.window.Update(func() {
		d.saving = false
		if renameErr != nil {
			d.readErr.Set(renameErr)
			return
		}
		d.readErr.Set(nil)
		if d.status.Peek().DisplayedGeneration == saveDocGen {
			if !overwritingOpen {
				ed.MarkSaved(saveReq)
			}
			d.path.Set(displayTarget)
			d.displayedName.Set(filepath.Base(displayTarget))
		}
	})
}

func (d *demo) detachOpenFileForReplace(tmpPath string, saveDocGen uint64) error {
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return err
	}
	detached := make(chan chan struct{}, 1)
	d.window.Update(func() {
		var waitClosed chan struct{}
		if d.ctx.Err() == nil && d.status.Peek().DisplayedGeneration == saveDocGen && d.openClosed != nil {
			waitClosed = d.openClosed
			d.openClosed = nil
			if d.openCancel != nil {
				d.openCancel()
				d.openCancel = nil
			}
			d.viewer.LoadBytes(d.ctx, data, pdf.RefreshDocument)
		}
		detached <- waitClosed
	})
	select {
	case ch := <-detached:
		if ch != nil {
			select {
			case <-ch:
			case <-d.ctx.Done():
				return d.ctx.Err()
			}
		}
		return nil
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

func (d *demo) exportPage(page int) {
	ed := d.viewer.Editor()
	if ed == nil || d.saving {
		return
	}
	d.saving = true
	window := d.window
	openPath := d.path.Peek()
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Export Page", DefaultPath: fmt.Sprintf("page-%d.pdf", page),
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		if err != nil || target == "" {
			window.Update(func() {
				d.saving = false
				if err != nil {
					d.readErr.Set(err)
				}
			})
			return
		}
		realTarget, mode, tmp, prepErr := prepareAtomicTempFile(target)
		if prepErr == nil && openPath != "" && sameFilePath(realTarget, openPath) {
			cleanupTempFile(tmp)
			prepErr = errors.New("cannot overwrite the currently open PDF when exporting pages")
		}
		if prepErr != nil {
			window.Update(func() {
				d.saving = false
				d.readErr.Set(prepErr)
			})
			return
		}
		window.Update(func() {
			if d.ctx.Err() != nil {
				d.saving = false
				go cleanupTempFile(tmp)
				return
			}
			req := ed.ExportPages(d.ctx, tmp, []int{page}, pdf.SaveOptions{}, func(expErr error) {
				if expErr != nil {
					d.saving = false
					d.readErr.Set(expErr)
					go cleanupTempFile(tmp)
					return
				}
				go func() {
					tmpPath := tmp.Name()
					err := syncAndCloseTempFile(tmp, mode)
					if err == nil {
						if err = os.Rename(tmpPath, realTarget); err != nil {
							_ = os.Remove(tmpPath)
						}
					}
					window.Update(func() {
						d.saving = false
						d.runEdit(err)
					})
				}()
			})
			if req == 0 {
				d.saving = false
				go cleanupTempFile(tmp)
			}
		})
	}()
}

func prepareAtomicTempFile(target string) (realTarget string, mode fs.FileMode, tmp *os.File, err error) {
	realTarget = resolveSaveTarget(target)
	mode = 0o644
	if info, statErr := os.Stat(realTarget); statErr == nil {
		mode = info.Mode().Perm()
	}
	tmp, err = os.CreateTemp(filepath.Dir(realTarget), ".mygo-pdf-*.tmp")
	if err != nil {
		return "", 0, nil, err
	}
	return realTarget, mode, tmp, nil
}

func resolveSaveTarget(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return filepath.Clean(path)
}

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ia, ib)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func syncAndCloseTempFile(tmp *os.File, mode fs.FileMode) error {
	path := tmp.Name()
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if syncErr != nil {
		_ = os.Remove(path)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return closeErr
	}
	_ = os.Chmod(path, mode)
	return nil
}

func cleanupTempFile(tmp *os.File) {
	if tmp == nil {
		return
	}
	path := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(path)
}

type systemFontCandidate struct {
	family string
	path   string
}

var (
	cjkFontFamilyOnce sync.Once
	cjkFontFamilyName string
)

func systemCJKFontFamily() string {
	cjkFontFamilyOnce.Do(func() {
		for _, c := range systemFontCandidates() {
			if info, err := os.Stat(c.path); err == nil && info.Size() > 0 {
				cjkFontFamilyName = c.family
				return
			}
		}
	})
	return cjkFontFamilyName
}

func systemFontResolver() func(family, sample string) ([]byte, error) {
	var once sync.Once
	var cached []byte
	return func(family, sample string) ([]byte, error) {
		if family == "" && !hasNonASCII(sample) {
			return nil, nil
		}
		once.Do(func() {
			for _, c := range systemFontCandidates() {
				if data, err := os.ReadFile(c.path); err == nil && len(data) > 0 {
					cached = data
					return
				}
			}
		})
		return cached, nil
	}
}

func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func systemFontCandidates() []systemFontCandidate {
	switch runtime.GOOS {
	case "darwin":
		return []systemFontCandidate{
			{family: "Arial Unicode MS", path: "/System/Library/Fonts/Supplemental/Arial Unicode.ttf"},
			{family: "Arial Unicode MS", path: "/Library/Fonts/Arial Unicode.ttf"},
		}
	case "windows":
		return []systemFontCandidate{
			{family: "SimHei", path: `C:\Windows\Fonts\simhei.ttf`},
			{family: "Arial Unicode MS", path: `C:\Windows\Fonts\arialuni.ttf`},
		}
	default:
		// PDFium FPDFText_LoadFont requires standalone TrueType (.ttf), not .ttc collections.
		return []systemFontCandidate{
			{family: "Noto Sans CJK SC", path: "/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttf"},
			{family: "Noto Sans", path: "/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf"},
			{family: "DejaVu Sans", path: "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"},
		}
	}
}
