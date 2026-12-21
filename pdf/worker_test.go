package pdf

import (
	"context"
	"errors"
	"image"
	"testing"
)

func TestPrefetchYieldsToNewVisibleGeometry(t *testing.T) {
	w := &worker{wake: make(chan struct{}, 1)}
	prefetch := rasterKey{Document: 1, Page: 3}
	w.submitPages([]rasterKey{prefetch}, prefetch, 0, nil)
	job := w.next()
	ctx := job.ctx
	if job.page != prefetch || !job.background {
		t.Fatal("expected a prefetch raster in flight")
	}
	visible := geometryKey{document: 1, page: 2}
	w.submitPages([]rasterKey{prefetch}, prefetch, 0, []geometryKey{visible})
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("prefetch did not yield to new visible geometry")
	}
	w.completeRasterTask(prefetch, false)
	if key := w.next().metadata; key != visible {
		t.Fatalf("next geometry key = %+v, want %+v", key, visible)
	}
}

func TestWorkerTileBatchingAndDeduplication(t *testing.T) {
	w := &worker{wake: make(chan struct{}, 1)}
	t1 := rasterKey{Document: 1, Page: 0, Size: image.Pt(1024, 1024), Tile: image.Rect(0, 0, 512, 512)}
	t2 := rasterKey{Document: 1, Page: 0, Size: image.Pt(1024, 1024), Tile: image.Rect(512, 0, 1024, 512)}
	t3 := rasterKey{Document: 1, Page: 0, Size: image.Pt(1024, 1024), Tile: image.Rect(0, 512, 512, 1024)}
	t4 := rasterKey{Document: 1, Page: 0, Size: image.Pt(1024, 1024), Tile: image.Rect(512, 512, 1024, 1024)}
	w.submitPages([]rasterKey{t1, t2, t3}, rasterKey{}, 0, nil)

	first := w.next()
	if first.page != t1 {
		t.Fatalf("first tile = %v, want %v", first.page, t1)
	}
	batch := []rasterResult{{key: t1}}
	next, _, ok := w.nextBatchTile(1, batch)
	if !ok || next != t2 {
		t.Fatalf("second tile = (%v, %t), want (%v, true)", next, ok, t2)
	}
	batch = append(batch, rasterResult{key: t2})

	// Simulate UI re-submitting demand mid-batch before t1/t2 are delivered.
	w.submitPages([]rasterKey{t1, t2, t3, t4}, rasterKey{}, 0, nil)
	next, _, ok = w.nextBatchTile(1, batch)
	if !ok || next != t3 {
		t.Fatalf("post-resubmit tile = (%v, %t), want deduplicated %v", next, ok, t3)
	}
	batch = append(batch, rasterResult{key: t3})

	// Urgent visible geometry must preempt further batching.
	w.submitPages([]rasterKey{t1, t2, t3, t4}, rasterKey{}, 0, []geometryKey{{document: 1, page: 0}})
	if _, _, ok := w.nextBatchTile(1, batch); ok {
		t.Fatal("nextBatchTile did not yield to pending visible geometry")
	}
	w.completeRasterBatch([]rasterKey{t1, t2, t3})
	if len(w.pages) != 1 || w.pages[0] != t4 {
		t.Fatalf("remaining queued tiles = %v, want [%v]", w.pages, t4)
	}
}
