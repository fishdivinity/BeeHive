//go:build !race

package attach

import (
	"image/color"
	"runtime"
	"testing"
)

// TestRenderThumbnailImageMemoryBoundedFor64MP 只在未启用 race
// 检测器时运行：race 插桩会放大 TotalAlloc，不能作为内存
// 测量。64 MP 的整帧 RGBA 副本为 256 MiB；保持
// 低于 64 MiB（包含编码器临时内存）即可证明不存在全尺寸中间图。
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
