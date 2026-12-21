package pdf

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestLoadNotificationsAllowReentrantOperations(t *testing.T) {
	updates := make(chan func(), 12)
	v := newViewer(func(fn func()) { updates <- fn }, testEngine(t))
	t.Cleanup(func() { v.Close(); <-v.Done() })

	var first, next uint64
	finished := false
	v.OnChange(func(s State) {
		if s.Loading || s.DisplayedGeneration == 0 {
			return
		}
		if s.DisplayedGeneration == first {
			v.Clear()
			next = v.LoadBytes(t.Context(), samplePDF(2), OpenDocument)
			return
		}
		if s.DisplayedGeneration != next || s.PageCount != 2 {
			t.Errorf("unexpected displayed document: %+v", s)
		}
		v.Close()
		finished = true
	})
	first = v.LoadBytes(t.Context(), samplePDF(4), OpenDocument)
	view := ui.NewTester(func() { v.View() }, 420, 360)
	t.Cleanup(func() { assertCleanTester(t, view) })
	await(t, updates, view, func() bool { return finished })
	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("close inside notification did not release the worker")
	}
}

func TestCancelQueuedDocumentPreservesDisplayedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name         string
		waitsForView bool
	}{
		{name: "before delivery"},
		{name: "while hidden", waitsForView: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updates := make(chan func(), 12)
			v := newViewer(func(fn func()) { updates <- fn }, testEngine(t))
			t.Cleanup(func() { v.Close(); <-v.Done() })
			visible := ui.NewSignal(true)
			view := ui.NewTester(func() {
				ui.Show(visible.Get, func() { v.View() })
			}, 420, 360)
			t.Cleanup(func() { assertCleanTester(t, view) })
			first := v.LoadBytes(t.Context(), samplePDF(4), OpenDocument)
			await(t, updates, view, func() bool {
				return v.State().DisplayedGeneration == first && len(v.wanted) == 0 && len(v.metadataWanted) == 0
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := v.LoadBytes(ctx, samplePDF(3), RefreshDocument)
			select {
			case result := <-updates:
				if tc.waitsForView {
					visible.Set(false)
					result()
					view.Frame()
					if !v.State().Loading || v.State().DisplayedGeneration != first {
						t.Fatal("hidden viewer did not wait for layout before replacing the document")
					}
					cancel()
				} else {
					cancel()
					result()
				}
			case <-time.After(5 * time.Second):
				t.Fatal("refresh result was not queued")
			}
			await(t, updates, view, func() bool { return !v.State().Loading })
			visible.Set(true)
			view.Frame()
			s := v.State()
			if s.RequestGeneration != request || s.DisplayedGeneration != first || !errors.Is(s.Err, context.Canceled) {
				t.Fatalf("unexpected state after cancel: %+v", s)
			}
			if tc.waitsForView {
				next := v.LoadBytes(t.Context(), samplePDF(2), RefreshDocument)
				await(t, updates, view, func() bool { return v.State().DisplayedGeneration == next })
			}
		})
	}
}

func TestGoToPageWithMultipleVisiblePages(t *testing.T) {
	v, view, updates := newTestView(t, 510, 900)

	for _, count := range []int{2, 10} {
		data := bytes.ReplaceAll(samplePDF(count), []byte("[0 0 300 430]"), []byte("[0 0 500 280]"))
		id := v.LoadBytes(t.Context(), data, OpenDocument)
		await(t, updates, view, func() bool { return v.State().DisplayedGeneration == id })
		if got := v.State().Page; got != 1 {
			t.Errorf("opening %d pages selected page %d, want 1", count, got)
		}
		for _, page := range []int{2, min(3, count), 1} {
			if !v.GoToPage(page) {
				t.Fatalf("GoToPage rejected page %d of %d", page, count)
			}
			view.Frame()
			if got := v.State().Page; got != page {
				t.Errorf("navigating to page %d of %d selected page %d", page, count, got)
			}
		}
		if count == 10 {
			view.Scroll(ui.Point{X: 100, Y: 100}, 0, 400)
			if got := v.State().Page; got != 3 {
				t.Errorf("scrolling selected page %d, want 3 at the viewport center", got)
			}
		}
	}
}

func TestViewerNavigationAndFit(t *testing.T) {
	v, view, updates := newTestView(t, 500, 350)
	v.LoadBytes(t.Context(), samplePDF(4), OpenDocument)
	await(t, updates, view, func() bool { return v.State().PageCount == 4 })
	v.SetZoom(2)
	if !v.GoToPage(2) || v.State().Page != 2 || v.State().Zoom != 2 || v.GoToPage(0) {
		t.Fatalf("unexpected navigation: %+v", v.State())
	}
	v.SetFit(FitPage)
	if s := v.State(); s.Fit != FitPage || s.Zoom != 1 || v.layout.page(1).H > v.height {
		t.Fatalf("unexpected page fit: %+v", s)
	}
	v.LoadBytes(t.Context(), samplePDF(3), OpenDocument)
	await(t, updates, view, func() bool { return v.State().PageCount == 3 })
	if v.State().Page != 1 || v.scrollY != 0 {
		t.Fatalf("new document did not start on page one: %+v", v.State())
	}
}
