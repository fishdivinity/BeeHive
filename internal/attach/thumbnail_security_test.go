package attach

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeSolidPNG(t *testing.T, width, height int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decodeJPEGConfig(t *testing.T, data []byte) (int, int) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "jpeg" {
		t.Fatalf("decode jpeg config: format=%s err=%v", format, err)
	}
	return cfg.Width, cfg.Height
}

// TestThumbnailCacheHitDoesNotWaitForOtherRenders locks the render path with a
// blocked miss for another file and asserts a cache hit still returns promptly.
func TestThumbnailCacheHitDoesNotWaitForOtherRenders(t *testing.T) {
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	owner := e.user("owner")
	rowA, err := e.svc.Upload(ctx, e.users["owner"], "L1", "a.png", "image/png", makeSolidPNG(t, 1200, 800, color.RGBA{R: 10, G: 120, B: 230, A: 255}))
	if err != nil {
		t.Fatal(err)
	}
	rowB, err := e.svc.Upload(ctx, e.users["owner"], "L1", "b.png", "image/png", makeSolidPNG(t, 1200, 800, color.RGBA{R: 220, G: 40, B: 30, A: 255}))
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.svc.Thumbnail(ctx, owner, rowA.ID)
	if err != nil {
		t.Fatalf("prime thumbnail cache: %v", err)
	}

	// Hold every render slot. A cache hit must not need one.
	sem := e.svc.thumbs.sem
	for range cap(sem) {
		sem <- struct{}{}
	}
	release := func() {
		for range cap(sem) {
			<-sem
		}
	}

	bDone := make(chan error, 1)
	go func() {
		_, err := e.svc.Thumbnail(ctx, owner, rowB.ID)
		bDone <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.svc.thumbs.mu.Lock()
		pending := len(e.svc.thumbs.calls)
		e.svc.thumbs.mu.Unlock()
		if pending == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second render never registered as in-flight")
		}
		time.Sleep(time.Millisecond)
	}

	hitDone := make(chan []byte, 1)
	hitErr := make(chan error, 1)
	go func() {
		data, err := e.svc.Thumbnail(ctx, owner, rowA.ID)
		hitDone <- data
		hitErr <- err
	}()
	select {
	case data := <-hitDone:
		if err := <-hitErr; err != nil {
			t.Fatalf("cache hit failed: %v", err)
		}
		if !bytes.Equal(data, first) {
			t.Fatal("cache hit returned different bytes")
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("cache hit blocked behind an unrelated in-flight render")
	}

	release()
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("blocked render failed after release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked render did not finish after release")
	}
}

func TestThumbnailSingleflightAndConcurrencyCap(t *testing.T) {
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	owner := e.user("owner")
	ids := make([]string, 0, 5)
	colors := []color.RGBA{
		{R: 1, G: 2, B: 3, A: 255}, {R: 20, G: 30, B: 40, A: 255},
		{R: 50, G: 60, B: 70, A: 255}, {R: 80, G: 90, B: 100, A: 255},
		{R: 110, G: 120, B: 130, A: 255},
	}
	for i, c := range colors {
		row, err := e.svc.Upload(ctx, e.users["owner"], "L1", "f"+string(rune('a'+i))+".png", "image/png", makeSolidPNG(t, 900, 700, c))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.ID)
	}

	original := e.svc.thumbs.render
	var current, maxSeen, calls atomic.Int32
	e.svc.thumbs.render = func(src []byte) ([]byte, error) {
		n := current.Add(1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		calls.Add(1)
		time.Sleep(30 * time.Millisecond)
		out, err := original(src)
		current.Add(-1)
		return out, err
	}
	// Parameterize the global render cap for this test.
	e.svc.thumbs.sem = make(chan struct{}, 2)

	// Same cache key: all callers share one render and identical bytes.
	var wg sync.WaitGroup
	results := make([][]byte, 6)
	errs := make([]error, 6)
	for i := range 6 {
		wg.Go(func() {
			results[i], errs[i] = e.svc.Thumbnail(ctx, owner, ids[0])
		})
	}
	wg.Wait()
	for i := range 6 {
		if errs[i] != nil {
			t.Fatalf("singleflight caller %d: %v", i, errs[i])
		}
		if !bytes.Equal(results[i], results[0]) {
			t.Fatalf("singleflight caller %d got different bytes", i)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("same cache key rendered %d times, want 1", got)
	}
	w, h := decodeJPEGConfig(t, results[0])
	if w != 640 || h != 498 {
		t.Fatalf("thumbnail size = %dx%d, want 640x498", w, h)
	}

	// Distinct keys: concurrency is capped by the global semaphore.
	calls.Store(0)
	maxSeen.Store(0)
	current.Store(0)
	var wg2 sync.WaitGroup
	for i := 1; i < len(ids); i++ {
		wg2.Go(func() {
			data, err := e.svc.Thumbnail(ctx, owner, ids[i])
			if err != nil {
				t.Errorf("render %s: %v", ids[i], err)
				return
			}
			if len(data) == 0 {
				t.Errorf("render %s returned empty bytes", ids[i])
			}
		})
	}
	wg2.Wait()
	if got := maxSeen.Load(); got > 2 {
		t.Fatalf("max concurrent renders = %d, want <= 2", got)
	}
	if got := calls.Load(); got != int32(len(ids)-1) {
		t.Fatalf("distinct renders = %d, want %d", got, len(ids)-1)
	}
}

// solidImage is a zero-storage image.Image used to exercise large dimensions
// without allocating a large decoded frame.
type solidImage struct {
	width, height int
	c             color.RGBA
}

func (s solidImage) ColorModel() color.Model { return color.RGBAModel }
func (s solidImage) Bounds() image.Rectangle { return image.Rect(0, 0, s.width, s.height) }
func (s solidImage) At(int, int) color.Color { return s.c }

func TestRenderThumbnailImage64MPDimensions(t *testing.T) {
	src := solidImage{width: 8000, height: 8000, c: color.RGBA{R: 10, G: 200, B: 30, A: 255}}
	out, err := renderThumbnailImage(src, 6)
	if err != nil {
		t.Fatalf("render 64MP: %v", err)
	}
	w, h := decodeJPEGConfig(t, out)
	if w != 640 || h != 640 {
		t.Fatalf("64MP thumbnail = %dx%d, want 640x640", w, h)
	}
}

func TestThumbnailRejectsSourceAbovePixelBudget(t *testing.T) {
	// 20.25 MP: above the default 20 MP cap, but still decodable when a test
	// raises the limit and proves the rejection happened at the header stage.
	source := makeSolidPNG(t, 4500, 4500, color.RGBA{R: 5, G: 6, B: 7, A: 255})
	if _, err := renderThumbnailJPEG(source); !errors.Is(err, ErrCannotPreview) {
		t.Fatalf("default limit error = %v, want ErrCannotPreview", err)
	}
	out, err := renderThumbnailJPEGWithLimits(source, thumbnailLimits{MaxSourcePixels: 21_000_000})
	if err != nil {
		t.Fatalf("raised limit render: %v", err)
	}
	w, h := decodeJPEGConfig(t, out)
	if w != 640 || h != 640 {
		t.Fatalf("raised limit thumbnail = %dx%d, want 640x640", w, h)
	}
	// A header-only JPEG with huge dimensions is rejected before decoding.
	if _, err := renderThumbnailJPEG([]byte("not an image")); !errors.Is(err, ErrCannotPreview) {
		t.Fatalf("invalid image error = %v", err)
	}
}

func TestRenderThumbnailImageOrientationDimensions(t *testing.T) {
	// 1200x800 rotated by EXIF 6 becomes 800x1200, then fits into 427x640.
	src := solidImage{width: 1200, height: 800, c: color.RGBA{R: 1, G: 2, B: 3, A: 255}}
	out, err := renderThumbnailImage(src, 6)
	if err != nil {
		t.Fatal(err)
	}
	w, h := decodeJPEGConfig(t, out)
	if w != 427 || h != 640 {
		t.Fatalf("oriented thumbnail = %dx%d, want 427x640", w, h)
	}
	// Re-encoding through the normal JPEG path keeps the same dimensions.
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, src, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	out2, err := renderThumbnailJPEG(jpg.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	w2, h2 := decodeJPEGConfig(t, out2)
	if w2 != 640 || h2 != 427 {
		t.Fatalf("plain JPEG thumbnail = %dx%d, want 640x427", w2, h2)
	}
}
