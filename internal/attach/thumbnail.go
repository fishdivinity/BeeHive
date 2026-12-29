package attach

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"sync"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	thumbnailMaxSide         = 640
	thumbnailJPEGQuality     = 78
	maxThumbnailSourcePixels = 20_000_000
	// maxThumbnailSourceBytes matches the attachment upload cap, so every
	// stored attachment that is otherwise decodable can still be previewed.
	maxThumbnailSourceBytes = int64(64 << 20)
	// maxThumbnailConcurrentRenders bounds simultaneous decodes. At the pixel
	// cap a decoded RGBA source is about 80 MB; with the 64 MiB source buffer
	// and small encoder scratch, two renders stay well under a 512 MiB slice of
	// a 1 GiB process budget.
	maxThumbnailConcurrentRenders = 2
)

// thumbnailLimits bounds the source accepted by one render. Tests pass smaller
// values to exercise the boundary without allocating large images.
type thumbnailLimits struct {
	MaxSourcePixels int64
}

func defaultThumbnailLimits() thumbnailLimits {
	return thumbnailLimits{MaxSourcePixels: maxThumbnailSourcePixels}
}

type thumbnailCall struct {
	done chan struct{}
	data []byte
	err  error
}

// thumbnailRenderer coalesces renders by cache key and limits how many render
// at once. Cache hits never touch its mutex or semaphore.
type thumbnailRenderer struct {
	mu     sync.Mutex
	calls  map[string]*thumbnailCall
	sem    chan struct{}
	render func([]byte) ([]byte, error)
}

func newThumbnailRenderer() *thumbnailRenderer {
	return &thumbnailRenderer{
		calls:  map[string]*thumbnailCall{},
		sem:    make(chan struct{}, maxThumbnailConcurrentRenders),
		render: renderThumbnailJPEG,
	}
}

// do runs fn once per key while concurrent callers wait for the leader's
// result. Global concurrency across keys is bounded by the semaphore.
func (r *thumbnailRenderer) do(ctx context.Context, key string, fn func() ([]byte, error)) ([]byte, error) {
	r.mu.Lock()
	if call, ok := r.calls[key]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.data, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &thumbnailCall{done: make(chan struct{})}
	r.calls[key] = call
	r.mu.Unlock()

	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		r.mu.Lock()
		if r.calls[key] == call {
			delete(r.calls, key)
		}
		call.data, call.err = nil, ctx.Err()
		r.mu.Unlock()
		close(call.done)
		return nil, ctx.Err()
	}
	data, err := func() ([]byte, error) {
		defer func() { <-r.sem }()
		return fn()
	}()
	r.mu.Lock()
	call.data, call.err = data, err
	if r.calls[key] == call {
		delete(r.calls, key)
	}
	r.mu.Unlock()
	close(call.done)
	return data, err
}

// Thumbnail 校验下载权限和原件存在后返回缩略图 JPEG；缓存损坏或格式不支持
// 时不会改动原件，缓存按 (file_id, sha256) 失效。
func (s *Service) Thumbnail(ctx context.Context, caller *store.User, fileID string) ([]byte, error) {
	dl, err := s.DownloadAuthorized(ctx, caller, fileID)
	if err != nil {
		return nil, err
	}
	root := s.Root()
	cacheDir, err := secureJoin(root, ThumbnailCacheDir)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte("v1:" + fileID + ":" + dl.SHA256))
	target, err := secureJoin(cacheDir, hex.EncodeToString(hash[:])+".jpg")
	if err != nil {
		return nil, err
	}
	// Fast path: a valid cache file needs neither the renderer lock nor the
	// global concurrency semaphore.
	if data, readErr := os.ReadFile(target); readErr == nil {
		return data, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("读取缩略图缓存：%w", readErr)
	}
	renderer := s.thumbs
	if renderer == nil {
		renderer = newThumbnailRenderer()
	}
	return renderer.do(ctx, target, func() ([]byte, error) {
		// Another process may have filled the cache between the miss and here.
		if data, readErr := os.ReadFile(target); readErr == nil {
			return data, nil
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("读取缩略图缓存：%w", readErr)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return nil, fmt.Errorf("创建缩略图缓存目录：%w", err)
		}
		source, err := readThumbnailSource(dl.Path, maxThumbnailSourceBytes)
		if err != nil {
			return nil, err
		}
		rendered, err := renderer.render(source)
		if err != nil {
			return nil, err
		}
		tempFile, err := os.CreateTemp(cacheDir, ".thumbnail-*.jpg")
		if err != nil {
			return nil, fmt.Errorf("创建缩略图临时文件：%w", err)
		}
		tempName := tempFile.Name()
		_, writeErr := tempFile.Write(rendered)
		closeErr := tempFile.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(tempName)
			if writeErr != nil {
				return nil, fmt.Errorf("写缩略图临时文件：%w", writeErr)
			}
			return nil, fmt.Errorf("关闭缩略图临时文件：%w", closeErr)
		}
		if err := os.Rename(tempName, target); err != nil {
			_ = os.Remove(tempName)
			if data, readErr := os.ReadFile(target); readErr == nil {
				return data, nil
			}
			return nil, fmt.Errorf("写入缩略图缓存：%w", err)
		}
		return rendered, nil
	})
}

// readThumbnailSource reads the original with a byte budget instead of
// pulling an unbounded file into memory.
func readThumbnailSource(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrFileMissing
		}
		return nil, fmt.Errorf("读取缩略图原件：%w", err)
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && maxBytes > 0 && info.Size() > maxBytes {
		return nil, ErrCannotPreview
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取缩略图原件：%w", err)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, ErrCannotPreview
	}
	return data, nil
}

func renderThumbnailJPEG(source []byte) ([]byte, error) {
	return renderThumbnailJPEGWithLimits(source, defaultThumbnailLimits())
}

func renderThumbnailJPEGWithLimits(source []byte, limits thumbnailLimits) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
	if err != nil {
		return nil, ErrCannotPreview
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, ErrCannotPreview
	}
	if limits.MaxSourcePixels > 0 && int64(cfg.Width)*int64(cfg.Height) > limits.MaxSourcePixels {
		// Reject from the header before image.Decode allocates the full frame.
		return nil, ErrCannotPreview
	}
	decoded, _, err := image.Decode(bytes.NewReader(source))
	if err != nil {
		return nil, ErrCannotPreview
	}
	orientation := jpegExifOrientation(source)
	if orientation < 2 || orientation > 8 {
		orientation = 1
	}
	return renderThumbnailImage(decoded, orientation)
}

// renderThumbnailImage renders an already decoded source. Orientation and
// downscaling are applied while sampling into the small destination image, so
// no full-size orientation or conversion copy is allocated.
func renderThumbnailImage(src image.Image, orientation int) ([]byte, error) {
	view := newOrientedThumbnailView(src, orientation)
	width, height := view.Bounds().Dx(), view.Bounds().Dy()
	if width <= 0 || height <= 0 {
		return nil, ErrCannotPreview
	}
	targetWidth, targetHeight := fitThumbnailSize(width, height)
	dst := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	if targetWidth == width && targetHeight == height {
		copyOpaqueThumbnail(dst, view)
	} else {
		resizeThumbnailBilinearInto(dst, view)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: thumbnailJPEGQuality}); err != nil {
		return nil, fmt.Errorf("编码缩略图：%w", err)
	}
	return out.Bytes(), nil
}

func fitThumbnailSize(width, height int) (int, int) {
	if width <= thumbnailMaxSide && height <= thumbnailMaxSide {
		return width, height
	}
	if width >= height {
		h := int(math.Round(float64(height) * thumbnailMaxSide / float64(width)))
		return thumbnailMaxSide, max(1, h)
	}
	w := int(math.Round(float64(width) * thumbnailMaxSide / float64(height)))
	return max(1, w), thumbnailMaxSide
}

// orientedThumbnailView exposes the EXIF-oriented image without allocating a
// rotated copy; At maps destination pixels back to the decoded source.
type orientedThumbnailView struct {
	src         image.Image
	orientation int
	bounds      image.Rectangle
}

// fastThumbnailImage adds a direct NRGBA sampler to avoid per-sample
// interface color conversion for the common decoded image types.
type fastThumbnailImage interface {
	image.Image
	nrgbaAt(x, y int) color.NRGBA
}

func newOrientedThumbnailView(src image.Image, orientation int) fastThumbnailImage {
	if orientation < 2 || orientation > 8 {
		return &thumbnailSourceView{src: src, bounds: image.Rect(0, 0, src.Bounds().Dx(), src.Bounds().Dy())}
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	outW, outH := w, h
	if orientation >= 5 {
		outW, outH = h, w
	}
	return &orientedThumbnailView{
		src:         src,
		orientation: orientation,
		bounds:      image.Rect(0, 0, outW, outH),
	}
}

func (v *orientedThumbnailView) ColorModel() color.Model { return color.NRGBAModel }
func (v *orientedThumbnailView) Bounds() image.Rectangle { return v.bounds }

func (v *orientedThumbnailView) At(x, y int) color.Color {
	return v.nrgbaAt(x, y)
}

func (v *orientedThumbnailView) nrgbaAt(x, y int) color.NRGBA {
	w, h := v.src.Bounds().Dx(), v.src.Bounds().Dy()
	var sx, sy int
	switch v.orientation {
	case 2:
		sx, sy = w-1-x, y
	case 3:
		sx, sy = w-1-x, h-1-y
	case 4:
		sx, sy = x, h-1-y
	case 5:
		sx, sy = y, x
	case 6:
		sx, sy = y, h-1-x
	case 7:
		sx, sy = w-1-y, h-1-x
	case 8:
		sx, sy = w-1-y, x
	default:
		sx, sy = x, y
	}
	minX, minY := v.src.Bounds().Min.X, v.src.Bounds().Min.Y
	c := rawNRGBA(v.src, minX+sx, minY+sy)
	// The upstream thumbnail pipeline flattens every source to opaque output.
	return color.NRGBA{R: c.R, G: c.G, B: c.B, A: 255}
}

// thumbnailSourceView normalizes a decoded image to zero-origin bounds without
// copying pixels.
type thumbnailSourceView struct {
	src    image.Image
	bounds image.Rectangle
}

func (v *thumbnailSourceView) ColorModel() color.Model { return v.src.ColorModel() }
func (v *thumbnailSourceView) Bounds() image.Rectangle { return v.bounds }
func (v *thumbnailSourceView) At(x, y int) color.Color {
	return v.src.At(v.src.Bounds().Min.X+x, v.src.Bounds().Min.Y+y)
}

func (v *thumbnailSourceView) nrgbaAt(x, y int) color.NRGBA {
	return rawNRGBA(v.src, v.src.Bounds().Min.X+x, v.src.Bounds().Min.Y+y)
}

func pixelNRGBA(src image.Image, x, y int) color.NRGBA {
	b := src.Bounds()
	if fast, ok := src.(fastThumbnailImage); ok {
		return fast.nrgbaAt(b.Min.X+x, b.Min.Y+y)
	}
	return color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
}

// rawNRGBA converts a decoded source pixel to NRGBA, using direct plane/Pix
// access for the standard decoder outputs. The result matches
// color.NRGBAModel.Convert(src.At(x, y)) so rendered bytes stay stable.
func rawNRGBA(src image.Image, x, y int) color.NRGBA {
	switch img := src.(type) {
	case *image.NRGBA:
		i := img.PixOffset(x, y)
		return color.NRGBA{R: img.Pix[i], G: img.Pix[i+1], B: img.Pix[i+2], A: img.Pix[i+3]}
	case *image.RGBA:
		i := img.PixOffset(x, y)
		r, g, b, a := img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]
		if a == 0xff {
			return color.NRGBA{R: r, G: g, B: b, A: 0xff}
		}
		if a == 0 {
			return color.NRGBA{}
		}
		unpremultiply := func(v uint8) uint8 {
			return uint8((uint32(v) * 0x101 * 0xffff / (uint32(a) * 0x101)) >> 8)
		}
		return color.NRGBA{R: unpremultiply(r), G: unpremultiply(g), B: unpremultiply(b), A: a}
	case *image.YCbCr:
		yi := img.YOffset(x, y)
		ci := img.COffset(x, y)
		r, g, b := color.YCbCrToRGB(img.Y[yi], img.Cb[ci], img.Cr[ci])
		return color.NRGBA{R: r, G: g, B: b, A: 0xff}
	case *image.Gray:
		v := img.Pix[img.PixOffset(x, y)]
		return color.NRGBA{R: v, G: v, B: v, A: 0xff}
	default:
		return color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
	}
}

func copyOpaqueThumbnail(dst *image.RGBA, src fastThumbnailImage) {
	bounds := dst.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			c := pixelNRGBA(src, x, y)
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = c.R, c.G, c.B, 255
		}
	}
}

// resizeThumbnailBilinearInto bilinearly samples src into dst. Only the
// destination-sized result and small coordinate tables are allocated.
func resizeThumbnailBilinearInto(dst *image.RGBA, src fastThumbnailImage) {
	srcBounds := src.Bounds()
	srcWidth, srcHeight := srcBounds.Dx(), srcBounds.Dy()
	dstBounds := dst.Bounds()
	dstWidth, dstHeight := dstBounds.Dx(), dstBounds.Dy()
	scaleX := float64(srcWidth) / float64(dstWidth)
	scaleY := float64(srcHeight) / float64(dstHeight)
	blend := func(a, b uint8, w float64) float64 {
		return float64(a)*(1-w) + float64(b)*w
	}
	channel := func(tl, tr, bl, br uint8, fx, fy float64) uint8 {
		top := blend(tl, tr, fx)
		bottom := blend(bl, br, fx)
		return uint8(math.Round(blendValue(top, bottom, fy)))
	}
	type xSpan struct {
		x0, x1 int
		fx     float64
	}
	xSpans := make([]xSpan, dstWidth)
	for x := range dstWidth {
		sx := (float64(x)+0.5)*scaleX - 0.5
		if sx < 0 {
			sx = 0
		}
		x0 := int(math.Floor(sx))
		if x0 >= srcWidth {
			x0 = srcWidth - 1
		}
		x1 := min(x0+1, srcWidth-1)
		fx := sx - float64(x0)
		if x0 == x1 {
			fx = 0
		}
		xSpans[x] = xSpan{x0: x0, x1: x1, fx: fx}
	}
	for y := range dstHeight {
		sy := (float64(y)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(math.Floor(sy))
		if y0 >= srcHeight {
			y0 = srcHeight - 1
		}
		y1 := min(y0+1, srcHeight-1)
		fy := sy - float64(y0)
		if y0 == y1 {
			fy = 0
		}
		for x := range dstWidth {
			span := xSpans[x]
			c00 := pixelNRGBA(src, span.x0, y0)
			c10 := pixelNRGBA(src, span.x1, y0)
			c01 := pixelNRGBA(src, span.x0, y1)
			c11 := pixelNRGBA(src, span.x1, y1)
			i := dst.PixOffset(dstBounds.Min.X+x, dstBounds.Min.Y+y)
			dst.Pix[i] = channel(c00.R, c10.R, c01.R, c11.R, span.fx, fy)
			dst.Pix[i+1] = channel(c00.G, c10.G, c01.G, c11.G, span.fx, fy)
			dst.Pix[i+2] = channel(c00.B, c10.B, c01.B, c11.B, span.fx, fy)
			dst.Pix[i+3] = 255
		}
	}
}

func blendValue(a, b, w float64) float64 {
	return a*(1-w) + b*w
}

func jpegExifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+1 < len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			break
		}
		length := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if length < 2 || pos+length > len(data) {
			break
		}
		payload := data[pos+2 : pos+length]
		if marker == 0xE1 && len(payload) >= 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
			return parseExifOrientation(payload[6:])
		}
		pos += length
	}
	return 1
}

func parseExifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOffset := int(order.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(tiff) {
		return 1
	}
	count := int(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	for i := range count {
		entry := ifdOffset + 2 + i*12
		if entry+12 > len(tiff) {
			break
		}
		tag := order.Uint16(tiff[entry : entry+2])
		typ := order.Uint16(tiff[entry+2 : entry+4])
		n := order.Uint32(tiff[entry+4 : entry+8])
		if tag == 0x0112 && typ == 3 && n == 1 {
			orientation := int(order.Uint16(tiff[entry+8 : entry+10]))
			if orientation >= 1 && orientation <= 8 {
				return orientation
			}
			return 1
		}
	}
	return 1
}
