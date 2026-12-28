package attach

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestRenderThumbnailJPEGSizeAndErrors(t *testing.T) {
	makePNG := func(width, height int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, width, height))
		for y := range height {
			for x := range width {
				img.SetRGBA(x, y, color.RGBA{R: 10, G: 120, B: 230, A: 255})
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, tc := range []struct {
		name, wantFormat      string
		width, height         int
		wantWidth, wantHeight int
	}{
		{"downscale", "jpeg", 1200, 800, 640, 427},
		{"small_no_upscale", "jpeg", 100, 50, 100, 50},
		{"portrait", "jpeg", 500, 1500, 213, 640},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderThumbnailJPEG(makePNG(tc.width, tc.height))
			if err != nil {
				t.Fatal(err)
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
			if err != nil || format != tc.wantFormat || cfg.Width != tc.wantWidth || cfg.Height != tc.wantHeight {
				t.Fatalf("got %dx%d %s err=%v want %dx%d %s", cfg.Width, cfg.Height, format, err, tc.wantWidth, tc.wantHeight, tc.wantFormat)
			}
		})
	}
	if _, err := renderThumbnailJPEG([]byte("not an image")); !errors.Is(err, ErrCannotPreview) {
		t.Fatalf("invalid source err = %v", err)
	}
}

func TestThumbnailEXIFOrientation(t *testing.T) {
	buildTIFF := func(order binary.ByteOrder, tag byte, orientation uint16) []byte {
		tiff := make([]byte, 8+2+12+4)
		if tag == 'I' {
			copy(tiff[:2], "II")
		} else {
			copy(tiff[:2], "MM")
		}
		order.PutUint16(tiff[2:4], 42)
		order.PutUint32(tiff[4:8], 8)
		order.PutUint16(tiff[8:10], 1)
		order.PutUint16(tiff[10:12], 0x0112)
		order.PutUint16(tiff[12:14], 3)
		order.PutUint32(tiff[14:18], 1)
		if tag == 'I' {
			order.PutUint16(tiff[18:20], orientation)
		} else {
			// MM 的 SHORT 值仍写入 entry 的 value 字段前两个字节（大端布局中同一偏移）。
			order.PutUint16(tiff[18:20], orientation)
		}
		return tiff
	}
	if got := parseExifOrientation(buildTIFF(binary.LittleEndian, 'I', 6)); got != 6 {
		t.Fatalf("little endian orientation = %d", got)
	}
	if got := parseExifOrientation(buildTIFF(binary.BigEndian, 'M', 8)); got != 8 {
		t.Fatalf("big endian orientation = %d", got)
	}
	if got := parseExifOrientation([]byte("bad")); got != 1 {
		t.Fatalf("bad tiff orientation = %d", got)
	}

	// 构造带 orientation=6 的 JPEG：转正后应为 427x640（800x1200 缩到长边 640）。
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 1200, 800)), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	tiff := buildTIFF(binary.LittleEndian, 'I', 6)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := make([]byte, 4+len(payload))
	segment[0], segment[1] = 0xFF, 0xE1
	binary.BigEndian.PutUint16(segment[2:4], uint16(2+len(payload)))
	copy(segment[4:], payload)
	encoded := jpg.Bytes()
	source := append(append([]byte{0xFF, 0xD8}, segment...), encoded[2:]...)
	out, err := renderThumbnailJPEG(source)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || format != "jpeg" || cfg.Width != 427 || cfg.Height != 640 {
		t.Fatalf("oriented thumbnail %dx%d %s err=%v", cfg.Width, cfg.Height, format, err)
	}
}
