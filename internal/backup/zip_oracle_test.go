package backup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type zipFixtureManifest struct {
	Fixtures []struct {
		File       string            `json:"file"`
		Password   string            `json:"password"`
		ShouldFail bool              `json:"should_fail"`
		Note       string            `json:"note"`
		Files      map[string]string `json:"files"`
	} `json:"fixtures"`
}

func loadZipFixtureManifest(t *testing.T) zipFixtureManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "manifest.json"))
	if err != nil {
		t.Fatalf("read zip fixture manifest: %v", err)
	}
	var m zipFixtureManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("parse zip fixture manifest: %v", err)
	}
	if len(m.Fixtures) < 15 {
		t.Fatalf("zip fixture manifest too small: %d", len(m.Fixtures))
	}
	return m
}

func readAllRegularFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func TestExtractZipFixturesFromIndependentOracle(t *testing.T) {
	m := loadZipFixtureManifest(t)
	expectErr := map[string]string{
		"bad_zipcrypto.zip":          "encrypted zip without AES is not supported",
		"bad_crc_plain.zip":          "CRC32 mismatch",
		"bad_crc_aes1.zip":           "CRC32 mismatch",
		"bad_size_plain.zip":         "size",
		"bad_size_aes.zip":           "size",
		"bad_truncated_member.zip":   "",
		"bad_truncated_tail.zip":     "",
		"bad_multi_volume.zip":       "multi-volume",
		"bad_multi_volume_zip64.zip": "multi-volume",
		"bad_traversal.zip":          "unsafe zip path",
	}
	for _, fx := range m.Fixtures {
		zipPath := filepath.Join("testdata", "fixtures", fx.File)
		t.Run(fx.File, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "out")
			err := ExtractZip(zipPath, dst, fx.Password)
			if fx.ShouldFail {
				if err == nil {
					t.Fatalf("%s (%s) unexpectedly extracted", fx.File, fx.Note)
				}
				if want, ok := expectErr[fx.File]; ok && want != "" && !strings.Contains(err.Error(), want) {
					t.Fatalf("%s error = %v, want contains %q", fx.File, err, want)
				}
				// 失败后目标目录不得留下文件/临时半成品。
				files := readAllRegularFiles(t, dst)
				if len(files) != 0 {
					t.Fatalf("%s left partial files: %v", fx.File, mapFileNames(files))
				}
				for name := range files {
					if strings.Contains(name, ".tmp") {
						t.Fatalf("%s left temp file %s", fx.File, name)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("extract %s (%s): %v", fx.File, fx.Note, err)
			}
			got := readAllRegularFiles(t, dst)
			if len(got) != len(fx.Files) {
				t.Fatalf("%s extracted %d files, want %d: %v", fx.File, len(got), len(fx.Files), mapFileNames(got))
			}
			for rel, b64 := range fx.Files {
				want, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					t.Fatalf("decode fixture %s: %v", rel, err)
				}
				if !bytes.Equal(got[rel], want) {
					t.Fatalf("%s file %q content mismatch (%d vs %d bytes)", fx.File, rel, len(got[rel]), len(want))
				}
			}
		})
	}
	// 错误密码：明确 bad password 且不留半成品。
	dst := filepath.Join(t.TempDir(), "badpw")
	err := ExtractZip(filepath.Join("testdata", "fixtures", "oracle_aes2_deflate.zip"), dst, "wrong-password")
	if err == nil || !strings.Contains(err.Error(), "bad password") {
		t.Fatalf("wrong password err = %v, want bad password", err)
	}
	if files := readAllRegularFiles(t, dst); len(files) != 0 {
		t.Fatalf("wrong password left files: %v", mapFileNames(files))
	}
	// 截断/篡改：截掉中央目录后必须报错。
	raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "oracle_aes2_deflate.zip"))
	if err != nil {
		t.Fatal(err)
	}
	trunc := filepath.Join(t.TempDir(), "trunc.zip")
	if err := os.WriteFile(trunc, raw[:len(raw)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ExtractZip(trunc, filepath.Join(t.TempDir(), "trunc-out"), "oracle-pass-中文"); err == nil {
		t.Fatal("truncated zip unexpectedly extracted")
	}
}

func mapFileNames(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

type testZipEntry struct {
	name        string
	flags       uint16
	method      uint16
	crc         uint32
	compressed  uint64
	uncomp      uint64
	offset      uint64
	extra       map[uint16][]byte
	localExtra  map[uint16][]byte
	versionNeed uint16
	madeBy      uint16
	localVer    uint16
}

func parseExtraMap(extra []byte) map[uint16][]byte {
	out := map[uint16][]byte{}
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		size := int(binary.LittleEndian.Uint16(extra[2:4]))
		if 4+size > len(extra) {
			break
		}
		out[id] = extra[4 : 4+size]
		extra = extra[4+size:]
	}
	return out
}

// readTestZipEntries 独立于生产解析器，直接从字节解析中央目录（支持 ZIP64）。
func readTestZipEntries(t *testing.T, raw []byte) []testZipEntry {
	t.Helper()
	if len(raw) < 22 {
		t.Fatalf("zip too small: %d", len(raw))
	}
	eocdOff := len(raw) - 22
	if binary.LittleEndian.Uint32(raw[eocdOff:eocdOff+4]) != 0x06054b50 {
		t.Fatalf("EOCD not at end (comment unsupported in test helper)")
	}
	count := uint64(binary.LittleEndian.Uint16(raw[eocdOff+10 : eocdOff+12]))
	cdSize := uint64(binary.LittleEndian.Uint32(raw[eocdOff+12 : eocdOff+16]))
	cdOff := uint64(binary.LittleEndian.Uint32(raw[eocdOff+16 : eocdOff+20]))
	if count == 0xFFFF || cdSize == 0xFFFFFFFF || cdOff == 0xFFFFFFFF {
		loc := eocdOff - 20
		if loc < 0 || binary.LittleEndian.Uint32(raw[loc:loc+4]) != 0x07064b50 {
			t.Fatalf("ZIP64 EOCD locator missing")
		}
		z64Off := binary.LittleEndian.Uint64(raw[loc+8 : loc+16])
		if binary.LittleEndian.Uint32(raw[z64Off:z64Off+4]) != 0x06064b50 {
			t.Fatalf("ZIP64 EOCD record signature missing at %d", z64Off)
		}
		count = binary.LittleEndian.Uint64(raw[z64Off+32 : z64Off+40])
		cdOff = binary.LittleEndian.Uint64(raw[z64Off+48 : z64Off+56])
	}
	entries := make([]testZipEntry, 0, count)
	pos := cdOff
	for i := uint64(0); i < count; i++ {
		if binary.LittleEndian.Uint32(raw[pos:pos+4]) != 0x02014b50 {
			t.Fatalf("bad central header at %d", pos)
		}
		madeBy := binary.LittleEndian.Uint16(raw[pos+4 : pos+6])
		verNeed := binary.LittleEndian.Uint16(raw[pos+6 : pos+8])
		flags := binary.LittleEndian.Uint16(raw[pos+8 : pos+10])
		method := binary.LittleEndian.Uint16(raw[pos+10 : pos+12])
		crc := binary.LittleEndian.Uint32(raw[pos+16 : pos+20])
		comp := uint64(binary.LittleEndian.Uint32(raw[pos+20 : pos+24]))
		uncomp := uint64(binary.LittleEndian.Uint32(raw[pos+24 : pos+28]))
		nameLen := int(binary.LittleEndian.Uint16(raw[pos+28 : pos+30]))
		extraLen := int(binary.LittleEndian.Uint16(raw[pos+30 : pos+32]))
		commentLen := int(binary.LittleEndian.Uint16(raw[pos+32 : pos+34]))
		offset := uint64(binary.LittleEndian.Uint32(raw[pos+42 : pos+46]))
		base := int(pos)
		name := string(raw[base+46 : base+46+nameLen])
		extra := parseExtraMap(raw[base+46+nameLen : base+46+nameLen+extraLen])
		if z, ok := extra[0x0001]; ok {
			zp := 0
			if binary.LittleEndian.Uint32(raw[pos+24:pos+28]) == 0xFFFFFFFF {
				uncomp = binary.LittleEndian.Uint64(z[zp : zp+8])
				zp += 8
			}
			if binary.LittleEndian.Uint32(raw[pos+20:pos+24]) == 0xFFFFFFFF {
				comp = binary.LittleEndian.Uint64(z[zp : zp+8])
				zp += 8
			}
			if binary.LittleEndian.Uint32(raw[pos+42:pos+46]) == 0xFFFFFFFF {
				offset = binary.LittleEndian.Uint64(z[zp : zp+8])
			}
		}
		e := testZipEntry{
			name: name, flags: flags, method: method, crc: crc, compressed: comp,
			uncomp: uncomp, offset: offset, extra: extra, versionNeed: verNeed, madeBy: madeBy,
		}
		// 本地文件头
		lh := int(offset)
		if binary.LittleEndian.Uint32(raw[lh:lh+4]) != 0x04034b50 {
			t.Fatalf("bad local header for %s", name)
		}
		e.localVer = binary.LittleEndian.Uint16(raw[lh+4 : lh+6])
		lnLen := int(binary.LittleEndian.Uint16(raw[lh+26 : lh+28]))
		leLen := int(binary.LittleEndian.Uint16(raw[lh+28 : lh+30]))
		e.localExtra = parseExtraMap(raw[lh+30+lnLen : lh+30+lnLen+leLen])
		entries = append(entries, e)
		pos += 46 + uint64(nameLen) + uint64(extraLen) + uint64(commentLen)
	}
	return entries
}

func TestEncryptedZipFixedHeaderBytesVersion51(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	files := writeTreeForZip(t, src)
	out := filepath.Join(root, "out.zip")
	if _, err := BuildEncryptedZip(src, out, "header-pass"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// 固定字节：local header 从 0 开始，offset 4..5 = 0x0033 (51)。
	if raw[0] != 0x50 || raw[1] != 0x4b || raw[2] != 0x03 || raw[3] != 0x04 {
		t.Fatalf("local header signature = % x", raw[:4])
	}
	if raw[4] != 0x33 || raw[5] != 0x00 {
		t.Fatalf("local version needed bytes = %02x %02x, want 33 00 (51)", raw[4], raw[5])
	}
	if binary.LittleEndian.Uint16(raw[8:10]) != 99 {
		t.Fatalf("local method = %d, want 99", binary.LittleEndian.Uint16(raw[8:10]))
	}
	entries := readTestZipEntries(t, raw)
	if len(entries) != len(files) {
		t.Fatalf("entries = %d, want %d", len(entries), len(files))
	}
	for _, e := range entries {
		if e.localVer != 51 || e.versionNeed != 51 {
			t.Fatalf("%s version needed local=%d central=%d, want 51", e.name, e.localVer, e.versionNeed)
		}
		if e.method != 99 {
			t.Fatalf("%s method = %d, want 99", e.name, e.method)
		}
		if e.madeBy&0xff != 20 && e.madeBy&0xff != 51 {
			t.Fatalf("%s version made by low byte = %d", e.name, e.madeBy&0xff)
		}
		if e.flags&zipFlagEncrypted == 0 {
			t.Fatalf("%s encrypted flag not set", e.name)
		}
		for _, ex := range []map[uint16][]byte{e.extra, e.localExtra} {
			body, ok := ex[0x9901]
			if !ok || len(body) != 7 {
				t.Fatalf("%s missing/invalid 0x9901 AES extra", e.name)
			}
			if v := binary.LittleEndian.Uint16(body[0:2]); v != 2 {
				t.Fatalf("%s AE version = %d, want 2", e.name, v)
			}
			if string(body[2:4]) != "AE" || body[4] != 3 || binary.LittleEndian.Uint16(body[5:7]) != 8 {
				t.Fatalf("%s AES extra = % x", e.name, body)
			}
		}
	}
	// 历史 version=20 归档仍可读由独立 fixture（oracle_aes2_version20.zip）覆盖。
}

func TestZipZIP64ThresholdHookAndCountOverflow(t *testing.T) {
	oldTh, oldCnt := zip64Threshold, zip64CountThreshold
	t.Cleanup(func() { zip64Threshold, zip64CountThreshold = oldTh, oldCnt })

	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "big.bin"), bytes.Repeat([]byte("ZIP64-ORACLE-"), 200), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "中文.txt"), []byte("中文 ZIP64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "empty.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// 小阈值强制走 ZIP64 路径（entry extra + EOCD64 + locator）。
	zip64Threshold = 64
	outZ64 := filepath.Join(root, "zip64.zip")
	if _, err := BuildEncryptedZip(src, outZ64, "zip64-pass"); err != nil {
		t.Fatalf("build zip64: %v", err)
	}
	raw, err := os.ReadFile(outZ64)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte{0x50, 0x4b, 0x06, 0x06}) {
		t.Fatal("ZIP64 EOCD record signature 0x06064b50 missing")
	}
	if !bytes.Contains(raw, []byte{0x50, 0x4b, 0x06, 0x07}) {
		t.Fatal("ZIP64 EOCD locator signature 0x07064b50 missing")
	}
	entries := readTestZipEntries(t, raw)
	sawEntryZIP64 := false
	for _, e := range entries {
		if _, ok := e.extra[0x0001]; ok {
			sawEntryZIP64 = true
		}
		if e.localVer != 51 || e.versionNeed != 51 {
			t.Fatalf("%s version needed = %d/%d, want max(51,45)=51", e.name, e.localVer, e.versionNeed)
		}
	}
	if !sawEntryZIP64 {
		t.Fatal("entry ZIP64 extra 0x0001 missing under small threshold")
	}
	// EOCD 哨兵：cdOffset/cdSize >= 64 时应为 0xFFFFFFFF 且存在 EOCD64。
	eocd := raw[len(raw)-22:]
	if binary.LittleEndian.Uint32(eocd[0:4]) != 0x06054b50 {
		t.Fatal("EOCD signature missing")
	}
	// Go 自解 + 独立 Python oracle 必须都能解。
	dst := filepath.Join(root, "z64-out")
	if err := ExtractZip(outZ64, dst, "zip64-pass"); err != nil {
		t.Fatalf("extract zip64 (small threshold): %v", err)
	}
	for _, name := range []string{"big.bin", "nested/中文.txt", "empty.bin"} {
		want, _ := os.ReadFile(filepath.Join(src, filepath.FromSlash(name)))
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("zip64 extracted %s mismatch err=%v", name, err)
		}
	}
	if out, ok := runZipOracle(t, "verify", outZ64, "zip64-pass", src); ok {
		t.Logf("python oracle: %s", out)
	}

	// 条目数阈值：强制 0xFFFF 哨兵 + ZIP64 EOCD。
	zip64Threshold = oldTh
	zip64CountThreshold = 2
	outCnt := filepath.Join(root, "count64.zip")
	if _, err := BuildEncryptedZip(src, outCnt, "count-pass"); err != nil {
		t.Fatalf("build count zip64: %v", err)
	}
	rawCnt, err := os.ReadFile(outCnt)
	if err != nil {
		t.Fatal(err)
	}
	eocdCnt := rawCnt[len(rawCnt)-22:]
	if binary.LittleEndian.Uint16(eocdCnt[8:10]) != 0xFFFF || binary.LittleEndian.Uint16(eocdCnt[10:12]) != 0xFFFF {
		t.Fatalf("EOCD entry count sentinel = %x/%x, want ffff/ffff", eocdCnt[8:10], eocdCnt[10:12])
	}
	if !bytes.Contains(rawCnt, []byte{0x50, 0x4b, 0x06, 0x06}) || !bytes.Contains(rawCnt, []byte{0x50, 0x4b, 0x06, 0x07}) {
		t.Fatal("count ZIP64 EOCD/locator missing")
	}
	dstCnt := filepath.Join(root, "count-out")
	if err := ExtractZip(outCnt, dstCnt, "count-pass"); err != nil {
		t.Fatalf("extract count zip64: %v", err)
	}
	got := readAllRegularFiles(t, dstCnt)
	want := readAllRegularFiles(t, src)
	if len(got) != len(want) {
		t.Fatalf("count zip64 extracted %d files, want %d", len(got), len(want))
	}
	for rel, data := range want {
		if !bytes.Equal(got[rel], data) {
			t.Fatalf("count zip64 file %s mismatch", rel)
		}
	}
	if out, ok := runZipOracle(t, "verify", outCnt, "count-pass", src); ok {
		t.Logf("python oracle: %s", out)
	}
}

func runZipOracle(t *testing.T, args ...string) (string, bool) {
	t.Helper()
	py, err := exec.LookPath("python")
	if err != nil {
		return "", false
	}
	script := filepath.Join("testdata", "zip_oracle.py")
	cmd := exec.CommandContext(context.Background(), py, append([]string{script}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			return "", false
		}
		t.Fatalf("zip oracle %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out)), true
}

// 独立 Python oracle 解 Go 写出的 AES zip（UTF-8 名、空文件、嵌套目录、AE-2）。
func TestZipIndependentPythonOracleInterop(t *testing.T) {
	if _, err := exec.LookPath("python"); err != nil {
		t.Skip("python not available; oracle interop covered by committed fixtures")
	}
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeTreeForZip(t, src)
	if err := os.WriteFile(filepath.Join(src, "large.bin"), bytes.Repeat([]byte("0123456789abcdef"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "go-aes.zip")
	if _, err := BuildEncryptedZip(src, out, "p@ss word 中文"); err != nil {
		t.Fatal(err)
	}
	outText, ok := runZipOracle(t, "verify", out, "p@ss word 中文", src)
	if !ok {
		t.Skip("pycryptodome not installed")
	}
	if !strings.HasPrefix(outText, "OK ") {
		t.Fatalf("python oracle output = %q", outText)
	}
	t.Logf("python oracle: %s", outText)
	// 新生成的独立 fixture 与提交版一致性由 gen-fixtures 脚本保证；这里再确认脚本可运行。
	genDir := filepath.Join(root, "regen")
	cmd := exec.CommandContext(context.Background(), "python", filepath.Join("testdata", "zip_oracle.py"), "gen-fixtures", genDir)
	if genOut, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("regenerate fixtures: %v\n%s", err, genOut)
	}
	regen, err := os.ReadFile(filepath.Join(genDir, "oracle_aes2_deflate.zip"))
	if err != nil {
		t.Fatalf("read regenerated fixture: %v", err)
	}
	committed, err := os.ReadFile(filepath.Join("testdata", "fixtures", "oracle_aes2_deflate.zip"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(regen, committed) {
		t.Fatal("committed oracle_aes2_deflate.zip differs from regenerated deterministic fixture")
	}
}

func measurePeakHeap(fn func()) uint64 {
	runtime.GC()
	var peak atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	fn()
	close(stop)
	wg.Wait()
	return peak.Load()
}

// 内存门控用例：512 MiB 重复数据（高度可压缩，输入仍按大小计）构建+解包，
// 断言峰值堆不随文件大小线性增长。可选大文件测试：BEHIVE_ZIP_MEMORY_TEST=1 go test ./internal/backup -run TestZipMemoryBounded -v
func TestZipMemoryBounded(t *testing.T) {
	if os.Getenv("BEHIVE_ZIP_MEMORY_TEST") != "1" {
		t.Skip("set BEHIVE_ZIP_MEMORY_TEST=1 to run 512 MiB memory-bound test")
	}
	const size = 512 << 20
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("BEEHIVE-COMPRESSIBLE-BLOCK-0123456789\n"), 4096)
	f, err := os.Create(filepath.Join(src, "repeat.bin"))
	if err != nil {
		t.Fatal(err)
	}
	written := 0
	for written < size {
		n := min(size-written, len(chunk))
		if _, err := f.Write(chunk[:n]); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		written += n
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(root, "big.zip")
	var buildPeak, extractPeak uint64
	buildPeak = measurePeakHeap(func() {
		if _, err := BuildEncryptedZip(src, zipPath, "mem-pass"); err != nil {
			t.Fatalf("build 512MiB zip: %v", err)
		}
	})
	dst := filepath.Join(root, "dst")
	extractPeak = measurePeakHeap(func() {
		if err := ExtractZip(zipPath, dst, "mem-pass"); err != nil {
			t.Fatalf("extract 512MiB zip: %v", err)
		}
	})
	st, err := os.Stat(filepath.Join(dst, "repeat.bin"))
	if err != nil || st.Size() != size {
		t.Fatalf("extracted size = %v err=%v, want %d", st, err, size)
	}
	zipInfo, _ := os.Stat(zipPath)
	t.Logf("512MiB input -> zip=%d bytes, peakHeap build=%d MiB extract=%d MiB",
		zipInfo.Size(), buildPeak>>20, extractPeak>>20)
	if buildPeak > 128<<20 || extractPeak > 128<<20 {
		t.Fatalf("peak heap too high: build=%d MiB extract=%d MiB (limit 128 MiB)", buildPeak>>20, extractPeak>>20)
	}
}

// 真实 >4 GiB 门控用例：稀疏零文件（4 GiB + 4 KiB）触发 64 位未压缩尺寸 ZIP64。
// 可选大文件测试：BEHIVE_ZIP_BIG_TEST=1 go test ./internal/backup -run TestZipReal4GiBZIP64Sparse -v -timeout 30m
func TestZipReal4GiBZIP64Sparse(t *testing.T) {
	if os.Getenv("BEHIVE_ZIP_BIG_TEST") != "1" {
		t.Skip("set BEHIVE_ZIP_BIG_TEST=1 to run real >4GiB ZIP64 test")
	}
	const bigSize = int64(4)<<30 + 4096
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(src, "sparse.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(bigSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "small.txt"), []byte("tail marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(root, "big4g.zip")
	start := time.Now()
	peak := measurePeakHeap(func() {
		if _, err := BuildEncryptedZip(src, zipPath, "big-pass"); err != nil {
			t.Fatalf("build >4GiB zip: %v", err)
		}
	})
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	entries := readTestZipEntries(t, raw)
	found := false
	for _, e := range entries {
		if e.name != "sparse.bin" {
			continue
		}
		found = true
		if e.uncomp != uint64(bigSize) {
			t.Fatalf("ZIP64 uncompressed size = %d, want %d", e.uncomp, bigSize)
		}
		if binary.LittleEndian.Uint32(raw[e.offset+22:e.offset+26]) != 0xFFFFFFFF {
			t.Fatalf("local uncompressed field not 0xFFFFFFFF sentinel")
		}
		if _, ok := e.localExtra[0x0001]; !ok {
			t.Fatal("local ZIP64 extra missing for >4GiB entry")
		}
		if _, ok := e.extra[0x0001]; !ok {
			t.Fatal("central ZIP64 extra missing for >4GiB entry")
		}
	}
	if !found {
		t.Fatal("sparse.bin entry missing")
	}
	dst := filepath.Join(root, "dst")
	extractPeak := measurePeakHeap(func() {
		if err := ExtractZip(zipPath, dst, "big-pass"); err != nil {
			t.Fatalf("extract >4GiB zip: %v", err)
		}
	})
	st, err := os.Stat(filepath.Join(dst, "sparse.bin"))
	if err != nil || st.Size() != bigSize {
		t.Fatalf("extracted big size = %v err=%v, want %d", st, err, bigSize)
	}
	tail, err := os.ReadFile(filepath.Join(dst, "small.txt"))
	if err != nil || string(tail) != "tail marker\n" {
		t.Fatalf("tail entry mismatch: %q err=%v", tail, err)
	}
	zipInfo, _ := os.Stat(zipPath)
	t.Logf(">4GiB sparse: input=%d bytes -> zip=%d bytes, elapsed=%s, peakHeap build=%d MiB extract=%d MiB",
		bigSize, zipInfo.Size(), time.Since(start), peak>>20, extractPeak>>20)
	if peak > 256<<20 || extractPeak > 256<<20 {
		t.Fatalf("peak heap too high: build=%d MiB extract=%d MiB (limit 256 MiB)", peak>>20, extractPeak>>20)
	}
}
