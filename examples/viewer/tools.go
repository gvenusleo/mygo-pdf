package main

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

func pageLabel(page int) string {
	if page == 0 {
		return ""
	}
	return strconv.Itoa(page)
}

func (d *demo) changed(state pdf.State) {
	prev := d.status.Peek()
	if state.DisplayedGeneration != prev.DisplayedGeneration || state.PageCount != prev.PageCount {
		if state.DisplayedGeneration != prev.DisplayedGeneration &&
			state.DisplayedGeneration == d.openGeneration && state.DisplayedGeneration != 0 {
			d.displayedName.Set(d.openName)
		}
		d.outline.Set(pdf.OutlineResult{})
		d.outlineID = 0
		d.outlineLoading.Set(false)
		d.cancelOverlayEdit()
		if state.DisplayedGeneration != prev.DisplayedGeneration {
			d.expanded.Clear()
			d.docMeta.Set(pdf.DocumentMetadata{})
			d.metaID = 0
			d.metaLoadedGen = 0
		}
	}
	if state.Loading && !prev.Loading {
		d.outlineLoading.Set(false)
	}
	d.status.Set(state)
	if state.Edit.Selected != prev.Edit.Selected || state.Edit.Revision != prev.Edit.Revision {
		d.syncSelectedAnnotation(state)
	}
	if d.pageField == nil || !d.pageField.Focused() {
		d.pageEntry.Set(pageLabel(state.Page))
	}
	if d.showOutline.Peek() {
		d.requestOutline()
	}
	if d.showInfo.Peek() {
		d.requestMetadata()
	}
}

func (d *demo) toggleInfo() {
	next := !d.showInfo.Peek()
	d.showInfo.Set(next)
	if next {
		d.requestMetadata()
	}
}

func (d *demo) requestMetadata() {
	st := d.status.Peek()
	if st.Loading || st.PageCount == 0 || d.metaLoadedGen == st.DisplayedGeneration {
		return
	}
	gen := st.DisplayedGeneration
	var reqID uint64
	reqID = d.viewer.ReadMetadata(d.ctx, func(meta pdf.DocumentMetadata, err error) {
		if reqID != d.metaID || err != nil {
			return
		}
		d.metaLoadedGen = gen
		d.docMeta.Set(meta)
	})
	d.metaID = reqID
}

func (d *demo) infoBar() {
	ui.Toolbar(func() {
		ui.Text(func() string { return formatMetadata(d.docMeta.Get()) }).
			Style(s.Grow(1), s.MinWidth(0), s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true)).
			Tooltip(func() string { return formatMetadata(d.docMeta.Get()) })
		toolbarButton("Close document info", closeIcon).OnClick(func() { d.showInfo.Set(false) })
	}).Label("Document metadata").Style(s.Width(s.Fill), s.Gap(6), s.Padding(0, chromeInset, 6))
}

func formatMetadata(m pdf.DocumentMetadata) string {
	var parts []string
	add := func(label, value string) {
		if value != "" {
			parts = append(parts, label+": "+value)
		}
	}
	add("Title", m.Title)
	add("Author", m.Author)
	add("Subject", m.Subject)
	add("Creator", m.Creator)
	add("Producer", m.Producer)
	if len(parts) == 0 {
		return "No document metadata"
	}
	return strings.Join(parts, "  ·  ")
}

func (d *demo) requestOutlineIfVisible() {
	if d.showOutline.Peek() {
		d.requestOutline()
	}
}

func (d *demo) focusFind() {
	if d.status.Peek().PageCount > 0 {
		d.setPreview(false)
		d.showFind.Set(true)
		ui.Flush()
		if d.findField != nil && d.findField.Valid() {
			d.findField.Focus()
			d.findField.SetTextSelection(0, math.MaxInt)
		}
	}
}

func (d *demo) findVisibilityChanged() {
	if d.showFind.Peek() {
		d.focusFind()
	} else {
		d.closeFind()
	}
}

func (d *demo) closeFind() {
	d.showFind.Set(false)
	d.viewer.ClearFind()
}

func (d *demo) findBar() {
	ui.Toolbar(func() {
		ui.Spacer()
		disabled := func() bool {
			st := d.status.Get()
			return st.PageCount == 0 || st.Loading
		}
		ui.Show(func() bool { return findMessage(d.status.Get().Find) != "" }, func() {
			ui.Text(func() string { return findMessage(d.status.Get().Find) }).
				Style(s.MaxWidth(160), s.TextColor(s.Palette.TextMuted), s.FontSize(12))
		})
		find := func(direction pdf.FindDirection) { d.viewer.Find(d.ctx, d.findQuery.Peek(), direction) }
		d.findField = ui.TextInput(d.findQuery).Placeholder("Find in document").
			OnSubmit(func() { find(pdf.FindForward) }).
			OnChange(d.viewer.ClearFind)
		d.findField.Label("Find text").
			Style(s.Width(192), s.Height(controlSize), s.PaddingX(8)).
			AutoFocus().
			Disabled(disabled).
			OnShortcut(0, ui.KeyEscape, d.closeFind)
		toolbarButton("Previous match", leftIcon).
			Disabled(func() bool { return disabled() || d.findQuery.Get() == "" }).
			OnClick(func() { find(pdf.FindBackward) })
		toolbarButton("Next match", rightIcon).
			Disabled(func() bool { return disabled() || d.findQuery.Get() == "" }).
			OnClick(func() { find(pdf.FindForward) })
		toolbarButton("Close find", closeIcon).OnClick(d.closeFind)
	}).Label("Search controls").Style(s.Width(s.Fill), s.Gap(6), s.Padding(0, chromeInset, 6))
}

func findMessage(state pdf.FindState) string {
	switch {
	case state.Err != nil:
		return state.Err.Error()
	case state.Searching:
		return "Searching…"
	case state.Page > 0:
		return fmt.Sprintf("Match on page %d", state.Page)
	case state.RequestGeneration > 0:
		return "No matches"
	default:
		return ""
	}
}

func (d *demo) requestOutline() {
	st := d.status.Peek()
	if st.Loading || d.outlineLoading.Peek() || d.outline.Peek().DisplayedGeneration == st.DisplayedGeneration {
		return
	}
	d.outlineID = d.viewer.ReadOutline(d.ctx, func(result pdf.OutlineResult) {
		if result.RequestGeneration == d.outlineID {
			d.outline.Set(result)
			d.outlineLoading.Set(false)
		}
	})
	d.outlineLoading.Set(d.outlineID != 0)
}

type outlineRow struct {
	entry pdf.OutlineEntry
	key   string
	depth int
}

func (d *demo) buildOutlineRows(entries []pdf.OutlineEntry, parent string, depth int) []outlineRow {
	var rows []outlineRow
	for i, entry := range entries {
		key := parent + "/" + strconv.Itoa(i)
		rows = append(rows, outlineRow{entry: entry, key: key, depth: depth})
		if len(entry.Children) > 0 && d.expanded.Has(key) {
			rows = append(rows, d.buildOutlineRows(entry.Children, key, depth+1)...)
		}
	}
	return rows
}

func (d *demo) outlineView() {
	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.MinHeight(0), s.Background(s.Palette.Background)).
		Label("Document outline").Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Height(32), s.PaddingX(chromeInset), s.Align(s.Center)).Children(func() {
			ui.Text("Outline").Style(s.FontWeight(s.Semibold))
		})
		ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0), s.Padding(6), s.Gap(6)).Children(func() {
			ui.Dynamic(func() {
				switch {
				case d.outlineLoading.Get():
					ui.Text("Reading outline…").Style(s.Padding(8), s.TextColor(s.Palette.TextMuted))
				case d.outline.Get().Err != nil:
					ui.Text(func() string {
						if err := d.outline.Get().Err; err != nil {
							return err.Error()
						}
						return ""
					}).Style(s.Padding(8), s.TextColor(s.Palette.Danger))
				case len(d.outline.Get().Entries) == 0:
					ui.Text("No bookmarks").Style(s.Padding(8), s.TextColor(s.Palette.TextMuted))
				default:
					ui.Show(func() bool { return d.outline.Get().Truncated }, func() {
						ui.Text("The outline is incomplete.").Style(s.PaddingX(8), s.TextColor(s.Palette.TextMuted))
					})
					ui.List(d.outlineRows, func(r outlineRow) string { return r.key }, func(row outlineRow, _ ui.ListRow) {
						d.outlineRow(row)
					}).Style(s.Grow(1))
				}
			})
		})
	})
}

func (d *demo) outlineRow(row outlineRow) {
	entry := row.entry
	name := cmp.Or(entry.Title, "Untitled bookmark")
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.PaddingStart(float32(min(row.depth, 5))*10)).Children(func() {
		if len(entry.Children) > 0 {
			isExpanded := func() bool { return d.expanded.Has(row.key) }
			label := func() string {
				if isExpanded() {
					return "Collapse " + name
				}
				return "Expand " + name
			}
			ui.ButtonBase().Style(s.Width(24), s.Height(controlSize)).
				Label(label).Tooltip(label).Expanded(isExpanded).
				OnClick(func() { d.expanded.Toggle(row.key) }).
				Children(func() {
					ui.Show(isExpanded, func() { toolbarIcon(downIcon) }, func() { toolbarIcon(rightIcon) })
				})
		}
		if entry.Page > 0 {
			c := ui.Current()
			isCurrent := func() bool { return d.status.Get().Page == entry.Page }
			btn := ui.ButtonBase().
				Style(
					s.Grow(1), s.MinWidth(0), s.Height(controlSize), s.PaddingX(6), s.Radius(func() float32 { return c.Theme().Radius }), s.Justify(s.Start),
					s.Hover(s.Background(s.Palette.SurfaceHover)),
					s.Pressed(s.Background(s.Palette.SurfacePressed)),
					s.When(isCurrent, s.Background(s.Palette.SurfacePressed)),
				).
				Label(name).Tooltip(name).
				OnClick(func() { d.viewer.GoToOutline(entry) }).
				Children(func() {
					ui.Text(name).Style(
						s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.FontSize(13),
						s.FontWeight(func() s.Weight {
							if isCurrent() {
								return s.Semibold
							}
							return s.Regular
						}),
					)
					ui.Textf("%d", entry.Page).Style(s.PaddingStart(6), s.TextColor(s.Palette.TextMuted), s.FontSize(12))
				})
			ui.Effect(func() {
				if isCurrent() {
					btn.Current(ui.CurrentPage)
				} else {
					btn.Current(ui.CurrentNone)
				}
			})
		} else {
			ui.Text(name).Style(s.Padding(8))
		}
	})
}
