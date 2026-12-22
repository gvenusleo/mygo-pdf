package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

func (d *demo) openPath(path, password string) {
	if d.openCancel != nil {
		d.openCancel()
	}
	ctx, cancel := context.WithCancel(d.ctx)
	d.openCancel = cancel
	d.path.Set(path)
	d.password.Set("")
	d.readErr.Set(nil)
	d.readID++
	closed := make(chan struct{})
	d.openClosed = closed
	id, window := d.readID, d.window
	go func() {
		defer close(closed)
		file, err := os.Open(path)
		var info os.FileInfo
		if err == nil {
			defer file.Close()
			info, err = file.Stat()
		}
		if err != nil {
			window.Update(func() {
				if ctx.Err() == nil && d.readID == id {
					d.readErr.Set(err)
				}
			})
			return
		}
		// A lock-free handoff lets cancellation close an unclaimed file even if
		// the window shuts down before it can run the queued update.
		lease := make(chan (<-chan struct{}), 1)
		var claimed atomic.Bool
		window.Update(func() {
			if ctx.Err() != nil || d.readID != id || claimed.Swap(true) {
				return
			}
			generation, released := d.viewer.LoadReaderAt(ctx, file, info.Size(), pdf.LoadOptions{Password: password})
			d.openGeneration, d.openName = generation, filepath.Base(path)
			lease <- released
		})
		select {
		case released := <-lease:
			<-released
		case <-ctx.Done():
			// After the UI claims the file, wait for PDFium before closing it.
			if claimed.Swap(true) {
				released := <-lease
				<-released
			}
		}
	}()
}

type loadStatusState struct {
	readErr      string
	showPassword bool
	loading      bool
	loadErr      string
}

func (d *demo) loadStatus() {
	status := ui.NewMemo(func() loadStatusState {
		if err := d.readErr.Get(); err != nil {
			return loadStatusState{readErr: err.Error()}
		}
		st := d.status.Get()
		if d.path.Get() != "" && !st.Loading && errors.Is(st.Err, pdf.ErrPassword) {
			return loadStatusState{showPassword: true}
		}
		if st.Loading {
			return loadStatusState{loading: true}
		}
		if st.Err != nil {
			return loadStatusState{loadErr: st.Err.Error()}
		}
		if st.Edit.Err != nil {
			return loadStatusState{loadErr: st.Edit.Err.Error()}
		}
		return loadStatusState{}
	})
	ui.Dynamic(func() {
		st := status.Get()
		switch {
		case st.readErr != "":
			ui.Text(st.readErr).Style(s.Padding(6, chromeInset), s.TextColor(s.Palette.Danger))
		case st.showPassword:
			ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Padding(6, chromeInset)).Children(func() {
				retry := func() { d.openPath(d.path.Peek(), d.password.Peek()) }
				d.passwordField = ui.TextInput(d.password).Password(true).Placeholder("PDF password").OnSubmit(retry)
				d.passwordField.Label("PDF password").Style(s.Height(controlSize))
				ui.PrimaryButton("Unlock").Style(s.Height(controlSize), s.PaddingX(10)).OnClick(retry)
				ui.Button("Cancel").Style(s.Height(controlSize), s.PaddingX(10)).OnClick(func() {
					if d.openCancel != nil {
						d.openCancel()
						d.openCancel = nil
					}
					d.path.Set("")
					d.password.Set("")
					d.viewer.Clear()
				})
			})
		case st.loading:
			ui.Text("Opening PDF…").Style(s.Padding(6, chromeInset), s.TextColor(s.Palette.TextMuted))
		case st.loadErr != "":
			ui.Text(st.loadErr).Style(s.Padding(6, chromeInset), s.TextColor(s.Palette.Danger))
		}
	})
}
