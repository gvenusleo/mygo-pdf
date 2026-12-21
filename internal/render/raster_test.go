package render

import (
	"image"
	"math"
	"testing"
)

func TestPageResolution(t *testing.T) {
	for _, test := range []struct {
		name          string
		resolution    PageResolution
		width, height float32
		want          image.Point
	}{
		{"display scale", FullPageResolution(2), 600, 800, image.Pt(1200, 1600)},
		{"full-page limit", FullPageResolution(2), 2000, 2000, image.Pt(2000, 2000)},
		{"preview at fit scale", PreviewResolution(2), 1200, 1600, image.Pt(600, 800)},
		{"preview below fit scale", PreviewResolution(0.5), 600, 800, image.Pt(600, 800)},
		{"preview limit", PreviewResolution(2), 4000, 4000, image.Pt(1000, 1000)},
		{"fallback budget", FallbackResolution(2, 2_000_000), 4000, 4000, image.Pt(500, 500)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.resolution.Size(test.width, test.height); got != test.want {
				t.Errorf("raster size = %v, want %v", got, test.want)
			}
		})
	}
}

func TestTileCacheBudget(t *testing.T) {
	if got := TileCacheBudget(900, 700, 2); got != TileBudget {
		t.Fatalf("small 2x viewport budget = %d, want floor %d", got, TileBudget)
	}
	if got := TileCacheBudget(1920, 1080, 2); got <= TileBudget || got >= MaxTileBudget {
		t.Fatalf("1080p 2x viewport budget = %d, want between %d and %d", got, TileBudget, MaxTileBudget)
	}
	if got := TileCacheBudget(2560, 1440, 2); got != MaxTileBudget {
		t.Fatalf("5K 2x viewport budget = %d, want cap %d", got, MaxTileBudget)
	}
	if got := TileCacheBudget(1e9, 1e9, 2); got != MaxTileBudget {
		t.Fatalf("huge viewport budget = %d, want cap %d", got, MaxTileBudget)
	}
	if got := TileCacheBudget(float32(math.NaN()), 700, 2); got != TileBudget {
		t.Fatalf("NaN viewport budget = %d, want floor %d", got, TileBudget)
	}
	if got := TileCacheBudget(float32(math.Inf(1)), 700, 2); got != TileBudget {
		t.Fatalf("+Inf viewport budget = %d, want floor %d", got, TileBudget)
	}
}
