//go:build !race

package attach

import (
	"image/color"
	"runtime"
	"testing"
)

// TestRenderThumbnailImageMemoryBoundedFor64MP runs only without the race
// detector: race instrumentation inflates TotalAlloc and is not a memory
// measurement. A single full-frame RGBA copy at 64 MP is 256 MiB; staying
// below 64 MiB (including encoder scratch) proves no full-size intermediate.
func TestRenderThumbnailImageMemoryBoundedFor64MP(t *testing.T) {
	src := solidImage{width: 8000, height: 8000, c: color.RGBA{R: 10, G: 200, B: 30, A: 255}}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, err := renderThumbnailImage(src, 6)
	if err != nil {
		t.Fatalf("render 64MP: %v", err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 64<<20 {
		t.Fatalf("64MP render allocated %d bytes; want <= 64 MiB (full-frame copies are not allowed)", allocated)
	}
	w, h := decodeJPEGConfig(t, out)
	if w != 640 || h != 640 {
		t.Fatalf("64MP thumbnail = %dx%d, want 640x640", w, h)
	}
}
