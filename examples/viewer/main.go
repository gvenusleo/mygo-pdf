package main

import (
	"context"
	_ "embed"
	"log"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

//go:embed sample.pdf
var sample []byte

type demo struct {
	window         *mygo.Window
	viewer         *pdf.Viewer
	ctx            context.Context
	cancel         context.CancelFunc
	readID         uint64
	openCancel     context.CancelFunc
	openClosed     chan struct{}
	openGeneration uint64
	openName       string
	opening        bool
	outlineID      uint64
	metaID         uint64
	metaLoadedGen  uint64

	status         *ui.Signal[pdf.State]
	readErr        *ui.Signal[error]
	preview        *ui.Signal[bool]
	path           *ui.Signal[string]
	password       *ui.Signal[string]
	displayedName  *ui.Signal[string]
	pageEntry      *ui.Signal[string]
	findQuery      *ui.Signal[string]
	showFind       *ui.Signal[bool]
	showEdit       *ui.Signal[bool]
	showInfo       *ui.Signal[bool]
	showOutline    *ui.Signal[bool]
	outlineWidth   *ui.Signal[float32]
	outline        *ui.Signal[pdf.OutlineResult]
	outlineLoading *ui.Signal[bool]
	docMeta        *ui.Signal[pdf.DocumentMetadata]
	expanded       *ui.Set[string]
	outlineRows    *ui.Memo[[]outlineRow]
	pageField      *ui.TextInputElement
	findField      *ui.TextInputElement
	passwordField  *ui.TextInputElement
	annotField     *ui.TextInputElement
	annotColorIdx  *ui.Signal[int]
	annotText      *ui.Signal[string]
	selectedAnnot  *ui.Signal[pdf.Annotation]
	textFontSize   *ui.Signal[float32]
	overlayEdit    *ui.Signal[hostOverlayEdit]
	overlayText    *ui.Signal[string]
	overlayField   *ui.TextAreaElement
	saving         bool
	pickingImage   bool
	importing      bool
}

func newDemo() *demo {
	return &demo{
		status:         ui.NewSignal(pdf.State{}),
		readErr:        ui.NewSignalFunc[error](nil, nil),
		preview:        ui.NewSignal(false),
		path:           ui.NewSignal(""),
		password:       ui.NewSignal(""),
		displayedName:  ui.NewSignal(""),
		pageEntry:      ui.NewSignal(""),
		findQuery:      ui.NewSignal(""),
		showFind:       ui.NewSignal(false),
		showEdit:       ui.NewSignal(false),
		showInfo:       ui.NewSignal(false),
		showOutline:    ui.NewSignal(true),
		outlineWidth:   ui.NewSignal[float32](180),
		outline:        ui.NewSignalFunc(pdf.OutlineResult{}, nil),
		outlineLoading: ui.NewSignal(false),
		docMeta:        ui.NewSignal(pdf.DocumentMetadata{}),
		expanded:       ui.NewSet[string](),
		annotColorIdx:  ui.NewSignal(0),
		annotText:      ui.NewSignal(""),
		selectedAnnot:  ui.NewSignalFunc(pdf.Annotation{}, nil),
		textFontSize:   ui.NewSignal[float32](12),
		overlayEdit:    ui.NewSignal(hostOverlayEdit{}),
		overlayText:    ui.NewSignal(""),
	}
}

func main() {
	d := newDemo()
	d.ctx, d.cancel = context.WithCancel(context.Background())
	mygo.App.WhenReady(d.start)
	err := mygo.App.Run()
	if d.viewer != nil {
		d.viewer.Close()
		<-d.viewer.Done()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func (d *demo) start() {
	d.window = mygo.NewWindow(mygo.WindowOptions{
		Title: "MyGo PDF", Width: 1040, Height: 760, MinWidth: 720, MinHeight: 460,
		Content: ui.View(d.view),
	})
	viewer, err := pdf.NewViewer(d.window, pdf.Options{
		Editable:         true,
		FontResolver:     systemFontResolver(),
		OnLink:           func(url string) { _ = mygo.Shell.OpenExternal(url) },
		OnEditAnnotation: d.beginOverlayEdit,
		Overlay:          d.viewOverlay,
		ContextMenu:      d.contextMenu,
	})
	if err != nil {
		log.Fatal(err)
	}
	d.viewer = viewer
	d.window.OnClosed(d.cancel)
	d.viewer.OnChange(d.changed)
	d.viewer.SetFit(pdf.FitPage)
	d.viewer.LoadBytes(d.ctx, sample, pdf.OpenDocument)
}

func (d *demo) open() {
	if d.opening {
		return
	}
	d.opening = true
	window := d.window
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: window, Title: "Open PDF", Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		window.Update(func() {
			d.opening = false
			if d.ctx.Err() != nil {
				return
			}
			if err != nil {
				d.readErr.Set(err)
				return
			}
			if len(paths) == 0 {
				return
			}
			d.openPath(paths[0], "")
		})
	}()
}

func (d *demo) setPreview(on bool) {
	if on == d.preview.Peek() {
		return
	}
	if on {
		d.cancelOverlayEdit()
		if ed := d.viewer.Editor(); ed != nil {
			ed.SetTool(pdf.ToolSelect)
		}
	}
	d.pageEntry.Set(pageLabel(d.status.Peek().Page))
	d.preview.Set(on)
}

func (d *demo) view() {
	c := ui.Current()
	d.outlineRows = ui.NewMemoFunc(func() []outlineRow {
		return d.buildOutlineRows(d.outline.Get().Entries, "", 0)
	}, nil)
	ui.Shortcut(ui.Cmd, ui.KeyP, func() { d.setPreview(!d.preview.Peek()) })
	ui.Shortcut(ui.Cmd, ui.KeyO, d.open)
	ui.Shortcut(ui.Cmd, ui.KeyS, d.save)
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyS, d.saveAs)
	ui.Shortcut(ui.Cmd, ui.KeyF, d.focusFind)
	ui.Shortcut(ui.Cmd, ui.KeyZ, d.undoShortcut)
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyZ, d.redoShortcut)

	light := readerChrome(ui.LightTheme())
	dark := readerChrome(ui.DarkTheme())
	c.SetThemes(&light, &dark)
	canvas := s.LightDark(
		light.Background.Mix(light.Text, 0.055),
		dark.Background.Mix(dark.Text, 0.055),
	)

	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
		ui.Show(func() bool { return !d.preview.Get() }, func() {
			d.toolbar()
			ui.Show(d.showEdit.Get, d.editBar)
			ui.Show(d.showInfo.Get, d.infoBar)
			ui.Show(d.showFind.Get, d.findBar)
			ui.Divider()
		})
		d.loadStatus()
		ui.Split(d.outlineWidth, d.outlineView, func() {
			ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.MinHeight(0), s.Background(canvas), s.Position(s.Relative)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.MinHeight(0)).Children(func() {
					d.viewer.View()
				})
				ui.Show(func() bool {
					st := d.status.Get()
					return !d.preview.Get() && d.showEdit.Get() &&
						(d.selectedAnnot.Get().ID != "" || st.Edit.HasPendingCrop || st.Edit.HasPendingImage)
				}, d.floatingAnnotBar)
			})
		}).
			Reset(180).
			Collapsed(func() bool { return d.preview.Get() || !d.showOutline.Get() }).
			LimitsFunc(func(room float32) ui.SplitLimits {
				return ui.SplitLimits{
					FirstMin:  140,
					FirstMax:  max(140, min(360, room*0.45)),
					SecondMin: 240,
				}
			}).
			Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0))
	})
}

func (d *demo) documentName() string {
	st := d.status.Get()
	if st.PageCount == 0 {
		return ""
	}
	name := d.displayedName.Get()
	if name == "" {
		name = "Sample.pdf"
	}
	if st.Edit.Dirty {
		return name + " *"
	}
	return name
}
