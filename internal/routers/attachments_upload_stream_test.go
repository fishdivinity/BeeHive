package routers

import (
	"bytes"
	"mime/multipart"
	"testing"
)

func parseMultipartFileHeader(t *testing.T, field, name string, data []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile(field, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, w.Boundary()).ReadForm(int64(len(data)) + 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	files := form.File[field]
	if len(files) != 1 {
		t.Fatalf("multipart files for %q = %d", field, len(files))
	}
	return files[0]
}

func TestReadUploadFileLimitedRejectsDeclaredSizeBeforeOpen(t *testing.T) {
	// 没有底层内容的请求头仍报告声明的大小。
	// 该辅助函数必须在调用 Open 之前按 Size 拒绝。
	fh := &multipart.FileHeader{Filename: "big.bin", Size: 2 << 20}
	data, tooLarge, apiErr := readUploadFileLimited(fh, 1<<20)
	if apiErr != nil || !tooLarge || data != nil {
		t.Fatalf("declared oversize = data:%d tooLarge:%v apiErr:%v", len(data), tooLarge, apiErr)
	}
}

func TestReadUploadFileLimitedStreamsAtLimit(t *testing.T) {
	const limit = 1 << 20
	payload := bytes.Repeat([]byte("a"), limit)
	fh := parseMultipartFileHeader(t, "file", "exact.png", payload)
	if fh.Size != limit {
		t.Fatalf("parsed size = %d, want %d", fh.Size, limit)
	}
	data, tooLarge, apiErr := readUploadFileLimited(fh, limit)
	if apiErr != nil || tooLarge || len(data) != limit {
		t.Fatalf("exact limit = data:%d tooLarge:%v apiErr:%v", len(data), tooLarge, apiErr)
	}
	if !bytes.Equal(data, payload) {
		t.Fatal("bounded read changed the payload")
	}
	// 超出一个字节：声明大小已超过上限。
	if data, tooLarge, apiErr := readUploadFileLimited(fh, limit-1); apiErr != nil || !tooLarge || data != nil {
		t.Fatalf("limit-1 = data:%d tooLarge:%v apiErr:%v", len(data), tooLarge, apiErr)
	}
	// 模拟没有声明大小的请求头：LimitReader 路径仍必须
	// 检测到超限，而不缓冲整个文件。
	fh.Size = 0
	if data, tooLarge, apiErr := readUploadFileLimited(fh, limit-1); apiErr != nil || !tooLarge || data != nil {
		t.Fatalf("streaming oversize = data:%d tooLarge:%v apiErr:%v", len(data), tooLarge, apiErr)
	}
	fh.Size = 0
	data, tooLarge, apiErr = readUploadFileLimited(fh, limit)
	if apiErr != nil || tooLarge || !bytes.Equal(data, payload) {
		t.Fatalf("streaming exact = data:%d tooLarge:%v apiErr:%v", len(data), tooLarge, apiErr)
	}
}
