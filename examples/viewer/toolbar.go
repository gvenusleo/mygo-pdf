package main

import (
	"fmt"
	"math"
	"strconv"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

const (
	controlSize = 30
	chromeInset = 12
)

func (d *demo) toolbar() {
	ui.Toolbar(func() {
		ui.Toggle(d.showOutline, "").Label("Outline").Tooltip("Outline").
			Style(s.Width(controlSize), s.Height(controlSize), s.Padding(0)).
			Disabled(func() bool { return d.status.Get().PageCount == 0 && !d.showOutline.Get() }).
			OnChange(d.requestOutlineIfVisible).
			Children(func() { toolbarIcon(outlineIcon) })
		ui.Row().Style(s.Width(0), s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(6), s.PaddingX(2)).Children(func() {
			ui.Show(func() bool { return d.documentName() != "" }, func() {
				toolbarIcon(documentIcon)
				ui.Text(d.documentName).TruncateMiddle().
					Style(s.Shrink(1), s.MinWidth(0), s.SingleLine(true), s.FontWeight(s.Semibold)).
					Tooltip(d.documentName)
			})
		})
		d.pageControls()
		d.zoomControls()
		ui.Toggle(d.showEdit, "Edit").Tooltip("Toggle editing tools").
			Style(s.Height(controlSize), s.PaddingX(8)).
			Disabled(func() bool { return d.status.Get().PageCount == 0 && !d.showEdit.Get() }).
			OnChange(d.editVisibilityChanged)
		ui.Toggle(d.showFind, "").Label("Find in document").Tooltip("Find in document").
			Style(s.Width(controlSize), s.Height(controlSize), s.Padding(0)).
			Disabled(func() bool { return d.status.Get().PageCount == 0 && !d.showFind.Get() }).
			OnChange(d.findVisibilityChanged).
			Children(func() { toolbarIcon(searchIcon) })
		ui.MenuButton("View", d.viewMenu).Style(s.Height(controlSize)).
			Disabled(func() bool { return d.status.Get().PageCount == 0 })
		ui.Button("Save").Style(s.Height(controlSize), s.PaddingX(8)).
			Disabled(func() bool { return d.status.Get().PageCount == 0 }).
			OnClick(d.save)
		ui.PrimaryButton("Open PDF").Style(s.Height(controlSize), s.PaddingX(10)).OnClick(d.open)
	}).Label("PDF controls").Style(s.Width(s.Fill), s.Gap(6), s.Padding(6, chromeInset))
}

func (d *demo) pageControls() {
	c := ui.Current()
	ui.Row().Style(s.Align(s.Center), s.Radius(func() float32 { return c.Theme().Radius }), s.BorderWidth(1), s.BorderColor(s.Palette.Border)).Children(func() {
		toolbarButton("Previous page", leftIcon).Style(s.Height(controlSize - 2)).
			Disabled(func() bool { return d.status.Get().Page <= 1 }).
			OnClick(func() { d.viewer.GoToPage(d.status.Peek().Page - 1) })
		d.pageField = ui.TextInput(d.pageEntry).
			Keyboard(ui.KeyboardNumber).
			OnSubmit(func() {
				page, err := strconv.Atoi(d.pageEntry.Peek())
				if err != nil || !d.viewer.GoToPage(page) {
					d.pageEntry.Set(pageLabel(d.status.Peek().Page))
				}
			})
		d.pageField.Label("Page number").
			Style(s.Width(48), s.Height(controlSize-2), s.PaddingX(2), s.BorderWidth(0), s.Background(s.Transparent), s.TextAlign(s.Center)).
			FocusRing(true).FocusRingOffset(-2).
			Disabled(func() bool { return d.status.Get().Page == 0 }).
			OnFocus(func(focused bool) {
				if !focused {
					d.pageEntry.Set(pageLabel(d.status.Peek().Page))
				}
			})
		ui.Text(func() string { return fmt.Sprintf("/ %d", d.status.Get().PageCount) }).
			Style(s.TextColor(s.Palette.TextMuted), s.SingleLine(true), s.PaddingEnd(4))
		toolbarButton("Next page", rightIcon).Style(s.Height(controlSize - 2)).
			Disabled(func() bool {
				st := d.status.Get()
				return st.Page >= st.PageCount
			}).
			OnClick(func() { d.viewer.GoToPage(d.status.Peek().Page + 1) })
	})
}

func (d *demo) zoomControls() {
	c := ui.Current()
	ui.Row().Style(s.Align(s.Center), s.Radius(func() float32 { return c.Theme().Radius }), s.BorderWidth(1), s.BorderColor(s.Palette.Border)).Children(func() {
		toolbarButton("Zoom out", minusIcon).Style(s.Height(controlSize - 2)).
			Disabled(func() bool {
				st := d.status.Get()
				return st.Page == 0 || st.Zoom <= st.MinZoom
			}).
			OnClick(func() { d.viewer.SetZoom(d.status.Peek().Zoom / 1.25) })
		ui.Text(func() string {
			return fmt.Sprintf("%d%%", int(math.Round(float64(d.status.Get().Zoom)*100)))
		}).Style(s.Width(39), s.TextAlign(s.Center), s.SingleLine(true))
		toolbarButton("Zoom in", plusIcon).Style(s.Height(controlSize - 2)).
			Disabled(func() bool {
				st := d.status.Get()
				return st.Page == 0 || st.Zoom >= st.MaxZoom
			}).
			OnClick(func() { d.viewer.SetZoom(d.status.Peek().Zoom * 1.25) })
	})
}

func (d *demo) viewMenu(menu *ui.Menu) {
	st := d.status.Peek()
	menu.Item("Fit width").Radio(st.Fit == pdf.FitWidth).OnClick(func() { d.viewer.SetFit(pdf.FitWidth) })
	menu.Item("Fit page").Radio(st.Fit == pdf.FitPage).OnClick(func() { d.viewer.SetFit(pdf.FitPage) })
	menu.Separator()
	menu.Item("Rotate clockwise").OnClick(func() { d.viewer.SetRotation(d.status.Peek().Rotation + 1) })
	menu.Item("Document info").Checked(d.showInfo.Peek()).OnClick(d.toggleInfo)
	menu.Item("Save As…").Shortcut(ui.Cmd|ui.Shift, ui.KeyS).OnClick(d.saveAs)
	menu.Item("Hide toolbar").Shortcut(ui.Cmd, ui.KeyP).OnClick(func() { d.setPreview(true) })
}

func toolbarButton(label string, draw iconPainter) ui.Element {
	return ui.Button("").Label(label).Tooltip(label).
		Style(s.Width(controlSize), s.Height(controlSize), s.Padding(0)).
		Children(func() { toolbarIcon(draw) })
}

// Icon paths use an 18 DIP grid to keep their stroke and alignment consistent.
type iconPainter func(*ui.Painter, ui.Rect, s.Color)

func toolbarIcon(draw iconPainter) {
	ui.Box().Style(s.Width(18), s.Height(18)).PassThrough(true).AccessHidden(true).Draw(func(p *ui.Painter, rect ui.Rect) {
		draw(p, rect, s.Palette.Text)
	})
}

func leftIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	var path ui.Path
	path.MoveTo(r.X+11, r.Y+4).LineTo(r.X+6, r.Y+9).LineTo(r.X+11, r.Y+14)
	p.StrokePath(&path, 1.5, color)
}

func rightIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	var path ui.Path
	path.MoveTo(r.X+7, r.Y+4).LineTo(r.X+12, r.Y+9).LineTo(r.X+7, r.Y+14)
	p.StrokePath(&path, 1.5, color)
}

func downIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	var path ui.Path
	path.MoveTo(r.X+4, r.Y+7).LineTo(r.X+9, r.Y+12).LineTo(r.X+14, r.Y+7)
	p.StrokePath(&path, 1.5, color)
}

func minusIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	p.Line(r.X+4, r.Y+9, r.X+14, r.Y+9, 1.5, color)
}

func plusIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	minusIcon(p, r, color)
	p.Line(r.X+9, r.Y+4, r.X+9, r.Y+14, 1.5, color)
}

func searchIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	p.Border(ui.Rect{X: r.X + 3, Y: r.Y + 3, W: 9, H: 9}, color, 1.5, 4.5)
	p.StrokePolyline([][2]float32{{r.X + 10.8, r.Y + 10.8}, {r.X + 15, r.Y + 15}}, 1.5, color)
}

func outlineIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	p.Border(ui.Rect{X: r.X + 2, Y: r.Y + 3, W: 14, H: 12}, color, 1.5, 2)
	p.Line(r.X+7, r.Y+3, r.X+7, r.Y+15, 1.5, color)
}

func documentIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	var path ui.Path
	path.MoveTo(r.X+5, r.Y+2.5).LineTo(r.X+10.5, r.Y+2.5).LineTo(r.X+14, r.Y+6).
		LineTo(r.X+14, r.Y+15.5).LineTo(r.X+4, r.Y+15.5).LineTo(r.X+4, r.Y+2.5).Close()
	path.MoveTo(r.X+10, r.Y+3).LineTo(r.X+10, r.Y+6.5).LineTo(r.X+13.5, r.Y+6.5)
	p.StrokePath(&path, 1.4, color)
}

func closeIcon(p *ui.Painter, r ui.Rect, color s.Color) {
	var path ui.Path
	path.MoveTo(r.X+5, r.Y+5).LineTo(r.X+13, r.Y+13)
	path.MoveTo(r.X+13, r.Y+5).LineTo(r.X+5, r.Y+13)
	p.StrokePath(&path, 1.5, color)
}
