package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	{"Rect", pdf.ToolRect},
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

func (d *demo) editBar() {
	ui.Toolbar(func() {
		ed := d.viewer.Editor()
		disabled := func() bool {
			st := d.status.Get()
			return ed == nil || st.PageCount == 0 || st.Loading
		}
		for _, item := range editTools {
			active := func() bool { return d.status.Get().Edit.Tool == item.tool }
			ui.Button(item.label).
				Style(
					s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12),
					s.When(active, s.Background(s.Palette.SurfacePressed)),
				).
				Disabled(disabled).
				OnClick(func() { d.selectEditTool(ed, item.tool) })
		}
		ui.Spacer()
		d.colorSwatches(ed, disabled)
		ui.Button("Undo").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			Disabled(func() bool { return disabled() || !d.status.Get().Edit.CanUndo }).
			OnClick(func() { _ = ed.Undo(d.ctx) })
		ui.Button("Redo").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			Disabled(func() bool { return disabled() || !d.status.Get().Edit.CanRedo }).
			OnClick(func() { _ = ed.Redo(d.ctx) })
		ui.MenuButton("Pages", d.pagesMenu).Style(s.Height(controlSize-2), s.FontSize(12)).
			Disabled(disabled)
	}).Label("Editing tools").Style(s.Width(s.Fill), s.Gap(4), s.Padding(0, chromeInset, 6))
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
	st.Color = editSwatches[idx].color
	ed.SetToolStyle(st)
	sel := d.selectedAnnot.Peek()
	if sel.ID != "" && sel.Page > 0 && swColor(sel.Kind, editSwatches[idx].color).A > 0 {
		c := swColor(sel.Kind, editSwatches[idx].color)
		_ = ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{Color: &c})
	}
}

func swColor(kind pdf.AnnotationKind, c pdf.RGBA) pdf.RGBA {
	if c.A == 0 {
		return c
	}
	if kind == pdf.AnnotationHighlight && c.A > 160 {
		c.A = 128
	}
	return c
}

func (d *demo) selectEditTool(ed *pdf.Editor, tool pdf.Tool) {
	if ed == nil {
		return
	}
	if d.status.Peek().HasSelection {
		var mk pdf.MarkupKind
		var isMarkup bool
		switch tool {
		case pdf.ToolHighlight:
			mk, isMarkup = pdf.MarkupHighlight, true
		case pdf.ToolUnderline:
			mk, isMarkup = pdf.MarkupUnderline, true
		case pdf.ToolStrikeout:
			mk, isMarkup = pdf.MarkupStrikeout, true
		}
		if isMarkup {
			var c pdf.RGBA
			if idx := d.annotColorIdx.Peek(); idx > 0 && idx < len(editSwatches) {
				c = swColor(pdf.AnnotationHighlight, editSwatches[idx].color)
				if mk != pdf.MarkupHighlight {
					c = editSwatches[idx].color
				}
			}
			if _, err := ed.HighlightSelection(d.ctx, mk, c); err == nil {
				return
			}
		}
	}
	ed.SetTool(tool)
}

var strokeWidthPresets = []float32{1, 2, 3, 5}
var fontSizePresets = []float32{12, 14, 18, 24}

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
								_ = ed.ApplyCrop(d.ctx)
							}
						})
					ui.Button("Cancel").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
						OnClick(func() {
							if ed != nil {
								ed.SetTool(pdf.ToolSelect)
							}
						})
				}, func() {
					d.selectedAnnotControls(ed)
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
		k := d.selectedAnnot.Get().Kind
		return k == pdf.AnnotationNote || k == pdf.AnnotationTextBox
	}, func() {
		d.annotField = ui.TextInput(d.annotText).Placeholder("Annotation text").
			OnSubmit(d.applyAnnotText)
		d.annotField.Label("Annotation text").
			Style(s.Width(200), s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12))
		ui.Button("Apply").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
			OnClick(d.applyAnnotText)
	})
	ui.Show(func() bool { return d.selectedAnnot.Get().Kind == pdf.AnnotationTextBox }, func() {
		d.fontSizeButtons(ed)
	})
	ui.Show(func() bool {
		k := d.selectedAnnot.Get().Kind
		return k == pdf.AnnotationInk || k == pdf.AnnotationRect || k == pdf.AnnotationArrow
	}, func() {
		d.strokeWidthButtons(ed)
	})
	ui.Show(func() bool { return d.selectedAnnot.Get().Kind == pdf.AnnotationRect }, func() {
		hasFill := func() bool { return d.selectedAnnot.Get().HasFill }
		ui.Button("Fill").
			Style(
				s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12),
				s.When(hasFill, s.Background(s.Palette.SurfacePressed)),
			).
			OnClick(func() { d.toggleRectFill(ed) })
	})
	ui.Button("Delete").Style(s.Height(controlSize-2), s.PaddingX(8), s.FontSize(12)).
		OnClick(func() {
			if ed != nil {
				_ = ed.DeleteSelected(d.ctx)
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
					_ = ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{StrokeWidth: &ww})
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
				if ed == nil {
					return
				}
				st := ed.ToolStyle()
				st.FontSize = sz
				ed.SetToolStyle(st)
				if sel := d.selectedAnnot.Peek(); sel.ID != "" && sel.Page > 0 {
					fs := sz
					_ = ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{FontSize: &fs})
				}
			})
	}
}

func (d *demo) toggleRectFill(ed *pdf.Editor) {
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
	_ = ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{HasFill: &next, FillColor: &fill})
}

func (d *demo) applyAnnotText() {
	ed := d.viewer.Editor()
	sel := d.selectedAnnot.Peek()
	if ed == nil || sel.ID == "" || sel.Page <= 0 {
		return
	}
	text := d.annotText.Peek()
	_ = ed.UpdateAnnotation(d.ctx, sel.Page, sel.ID, pdf.AnnotationPatch{Contents: &text})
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
	if prev.ID != a.ID || (d.annotField == nil || !d.annotField.Focused()) {
		d.annotText.Set(a.Contents)
	}
}

func (d *demo) textFieldFocused() bool {
	if ed := d.viewer.Editor(); ed != nil && ed.EditingText() {
		return true
	}
	return (d.pageField != nil && d.pageField.Focused()) ||
		(d.findField != nil && d.findField.Focused()) ||
		(d.passwordField != nil && d.passwordField.Focused()) ||
		(d.annotField != nil && d.annotField.Focused())
}

func (d *demo) undoShortcut() {
	if d.textFieldFocused() {
		return
	}
	if ed := d.viewer.Editor(); ed != nil && d.status.Peek().Edit.CanUndo {
		_ = ed.Undo(d.ctx)
	}
}

func (d *demo) redoShortcut() {
	if d.textFieldFocused() {
		return
	}
	if ed := d.viewer.Editor(); ed != nil && d.status.Peek().Edit.CanRedo {
		_ = ed.Redo(d.ctx)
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
	case pdf.AnnotationRect:
		return "Rectangle"
	case pdf.AnnotationArrow:
		return "Arrow"
	case pdf.AnnotationTextBox:
		return "Text box"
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
	menu.Item("Rotate page 90° CW").OnClick(func() { _ = ed.RotatePages(d.ctx, []int{page}, 1) })
	menu.Item("Reset page crop").OnClick(func() { _ = ed.ResetCrop(d.ctx, []int{page}) })
	menu.Separator()
	menu.Item("Insert blank page after").OnClick(func() { _ = ed.InsertBlankPage(d.ctx, page, pdf.PageSize{}) })
	menu.Item("Import PDF after…").OnClick(func() { d.importAfter(page) })
	menu.Item("Move page up").Disabled(page <= 1).OnClick(func() { _ = ed.MovePages(d.ctx, []int{page}, page-1) })
	menu.Item("Move page down").Disabled(page >= st.PageCount).OnClick(func() { _ = ed.MovePages(d.ctx, []int{page}, page+1) })
	menu.Item("Delete page").Disabled(st.PageCount <= 1).OnClick(func() { _ = ed.DeletePages(d.ctx, []int{page}) })
	menu.Separator()
	menu.Item("Flatten page").OnClick(func() { _ = ed.FlattenPage(d.ctx, page, pdf.FlattenDisplay) })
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
			_ = ed.ImportPages(d.ctx, data, "", nil, afterPage)
		})
	}()
}

func (d *demo) saveAs() {
	ed := d.viewer.Editor()
	if ed == nil || d.saving || d.status.Peek().PageCount == 0 {
		return
	}
	d.saving = true
	window := d.window
	defaultName := d.displayedName.Peek()
	if defaultName == "" {
		defaultName = "edited.pdf"
	}
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Save PDF", DefaultPath: defaultName,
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
	var buf bytes.Buffer
	req := ed.Save(d.ctx, &buf, pdf.SaveOptions{}, func(saveErr error) {
		if saveErr != nil {
			d.saving = false
			d.readErr.Set(saveErr)
			return
		}
		data := bytes.Clone(buf.Bytes())
		// Only detach LoadReaderAt when overwriting the currently open local file handle.
		overwritingOpen := d.openClosed != nil && d.path.Peek() != "" && filepath.Clean(target) == filepath.Clean(d.path.Peek())
		window := d.window
		go func() {
			tmpPath, writeErr := writeTempFile(target, data)
			if writeErr != nil {
				window.Update(func() {
					d.saving = false
					d.readErr.Set(writeErr)
				})
				return
			}
			var waitClosed chan struct{}
			if overwritingOpen {
				detached := make(chan chan struct{}, 1)
				window.Update(func() {
					waitClosed = d.openClosed
					d.openClosed = nil
					if waitClosed != nil {
						d.viewer.LoadBytes(d.ctx, bytes.Clone(data), pdf.RefreshDocument)
					}
					detached <- waitClosed
				})
				if ch := <-detached; ch != nil {
					<-ch
				}
			}
			renameErr := os.Rename(tmpPath, target)
			if renameErr != nil {
				_ = os.Remove(tmpPath)
			}
			window.Update(func() {
				d.saving = false
				if renameErr != nil {
					d.readErr.Set(renameErr)
					return
				}
				d.readErr.Set(nil)
				if !overwritingOpen {
					ed.MarkSaved()
				}
				d.path.Set(target)
				d.displayedName.Set(filepath.Base(target))
			})
		}()
	})
	if req == 0 {
		d.saving = false
	}
}

func (d *demo) exportPage(page int) {
	ed := d.viewer.Editor()
	if ed == nil || d.saving {
		return
	}
	d.saving = true
	window := d.window
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Export Page", DefaultPath: "page.pdf",
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		window.Update(func() {
			if d.ctx.Err() != nil || err != nil || target == "" {
				d.saving = false
				return
			}
			var buf bytes.Buffer
			req := ed.ExportPages(d.ctx, &buf, []int{page}, pdf.SaveOptions{}, func(expErr error) {
				if expErr != nil {
					d.saving = false
					d.readErr.Set(expErr)
					return
				}
				data := bytes.Clone(buf.Bytes())
				go func() {
					writeErr := writeFileAtomic(target, data)
					window.Update(func() {
						d.saving = false
						if writeErr != nil {
							d.readErr.Set(writeErr)
						}
					})
				}()
			})
			if req == 0 {
				d.saving = false
			}
		})
	}()
}

func systemFontResolver() func(family, sample string) ([]byte, error) {
	var once sync.Once
	var cached []byte
	return func(_, _ string) ([]byte, error) {
		once.Do(func() {
			for _, p := range systemFontCandidates() {
				if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
					cached = data
					return
				}
			}
		})
		return cached, nil
	}
}

func systemFontCandidates() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"/System/Library/Fonts/Supplemental/Arial Unicode.ttf",
			"/Library/Fonts/Arial Unicode.ttf",
		}
	case "windows":
		return []string{
			`C:\Windows\Fonts\simhei.ttf`,
			`C:\Windows\Fonts\arialuni.ttf`,
		}
	default:
		return []string{
			"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttf",
			"/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
			"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		}
	}
}

func writeTempFile(path string, data []byte) (string, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".mygo-pdf-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

func writeFileAtomic(path string, data []byte) error {
	tmpPath, err := writeTempFile(path, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
