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
	"math"
	"os"
	"sync"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	thumbnailMaxSide         = 640
	maxThumbnailSourcePixels = 64_000_000
	thumbnailJPEGQuality     = 78
)

// thumbnailMu 串行化缓存生成，避免并发请求同时写同一个缓存目标。
var thumbnailMu sync.Mutex

// Thumbnail 校验下载权限和原件存在后返回缩略图 JPEG；缓存损坏或格式不支持
// 时不会改动原件，缓存按 (file_id, sha256) 失效。
func (s *Service) Thumbnail(ctx context.Context, caller *store.User, fileID string) ([]byte, error) {
	dl, err := s.DownloadAuthorized(ctx, caller, fileID)
	if err != nil {
		return nil, err
	}
	cacheDir, err := secureJoin(s.Root(), ".thumbnails")
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte("v1:" + fileID + ":" + dl.SHA256))
	target, err := secureJoin(cacheDir, hex.EncodeToString(hash[:])+".jpg")
	if err != nil {
		return nil, err
	}
	thumbnailMu.Lock()
	defer thumbnailMu.Unlock()
	if data, readErr := os.ReadFile(target); readErr == nil {
		return data, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("读取缩略图缓存：%w", readErr)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建缩略图缓存目录：%w", err)
	}
	source, err := os.ReadFile(dl.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrFileMissing
		}
		return nil, fmt.Errorf("读取缩略图原件：%w", err)
	}
	rendered, err := renderThumbnailJPEG(source)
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
}

func renderThumbnailJPEG(source []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
	if err != nil {
		return nil, ErrCannotPreview
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		int64(cfg.Width)*int64(cfg.Height) > maxThumbnailSourcePixels {
		return nil, ErrCannotPreview
	}
	decoded, _, err := image.Decode(bytes.NewReader(source))
	if err != nil {
		return nil, ErrCannotPreview
	}
	if orientation := jpegExifOrientation(source); orientation >= 2 && orientation <= 8 {
		decoded = orientThumbnailImage(decoded, orientation)
	}
	width, height := decoded.Bounds().Dx(), decoded.Bounds().Dy()
	targetWidth, targetHeight := fitThumbnailSize(width, height)
	var resized image.Image
	if targetWidth == width && targetHeight == height {
		resized = opaqueThumbnailImage(decoded)
	} else {
		resized = resizeThumbnailBilinear(decoded, targetWidth, targetHeight)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, resized, &jpeg.Options{Quality: thumbnailJPEGQuality}); err != nil {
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

func opaqueThumbnailImage(src image.Image) *image.RGBA {
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			i := out.PixOffset(x, y)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = c.R, c.G, c.B, 255
		}
	}
	return out
}

func thumbnailNRGBA(src image.Image) *image.NRGBA {
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			i := out.PixOffset(x, y)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = c.R, c.G, c.B, c.A
		}
	}
	return out
}

func resizeThumbnailBilinear(src image.Image, dstWidth, dstHeight int) *image.RGBA {
	converted := thumbnailNRGBA(src)
	srcWidth, srcHeight := converted.Bounds().Dx(), converted.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstWidth, dstHeight))
	scaleX := float64(srcWidth) / float64(dstWidth)
	scaleY := float64(srcHeight) / float64(dstHeight)
	blend := func(a, b uint8, w float64) float64 {
		return float64(a)*(1-w) + float64(b)*w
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
			c00 := converted.NRGBAAt(x0, y0)
			c10 := converted.NRGBAAt(x1, y0)
			c01 := converted.NRGBAAt(x0, y1)
			c11 := converted.NRGBAAt(x1, y1)
			channel := func(tl, tr, bl, br uint8) uint8 {
				top := blend(tl, tr, fx)
				bottom := blend(bl, br, fx)
				return uint8(math.Round(blendValue(top, bottom, fy)))
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i] = channel(c00.R, c10.R, c01.R, c11.R)
			dst.Pix[i+1] = channel(c00.G, c10.G, c01.G, c11.G)
			dst.Pix[i+2] = channel(c00.B, c10.B, c01.B, c11.B)
			dst.Pix[i+3] = 255
		}
	}
	return dst
}

func blendValue(a, b, w float64) float64 {
	return a*(1-w) + b*w
}

func orientThumbnailImage(src image.Image, orientation int) *image.RGBA {
	bounds := src.Bounds()
	srcWidth, srcHeight := bounds.Dx(), bounds.Dy()
	dstWidth, dstHeight := srcWidth, srcHeight
	if orientation >= 5 && orientation <= 8 {
		dstWidth, dstHeight = srcHeight, srcWidth
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstWidth, dstHeight))
	for y := range srcHeight {
		for x := range srcWidth {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			var dx, dy int
			switch orientation {
			case 2:
				dx, dy = srcWidth-1-x, y
			case 3:
				dx, dy = srcWidth-1-x, srcHeight-1-y
			case 4:
				dx, dy = x, srcHeight-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = srcHeight-1-y, x
			case 7:
				dx, dy = srcHeight-1-y, srcWidth-1-x
			case 8:
				dx, dy = y, srcWidth-1-x
			default:
				dx, dy = x, y
			}
			i := dst.PixOffset(dx, dy)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = c.R, c.G, c.B, 255
		}
	}
	return dst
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
