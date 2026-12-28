package backup

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// WinZip AES（AE-1/AE-2）实现：写 AES-256 + Deflate（与 pyzipper.AESZipFile 兼容），
// 读本地文件/目录树里的同类 zip（含不加密的普通 zip 条目与 ZIP64 归档）。
//
// 布局（每文件）：local header(method=99, flag bit0, extra 0x9901) +
// salt(16) + password_verification(2) + AES-CTR(ciphertext(deflate(data))) +
// HMAC-SHA1(mac_key, ciphertext)[:10]。AE-2 的 CRC 恒为 0。
//
// 写端先流式压缩+加密到同目录临时 entry 文件（定稿尺寸/HMAC），再写 local header 并拷贝；
// 读端基于 os.File + SectionReader 流式解密/解压到目标临时文件，成功后 rename。
// 两侧内存占用与 entry 大小无关（固定 32 KiB 流缓冲）。

const (
	zipMethodStore    = 0
	zipMethodDeflate  = 8
	zipMethodWinZipAE = 99
	winZipAESExtraID  = 0x9901
	zip64ExtraID      = 0x0001
	winZipAESVersion1 = 1
	winZipAESVersion2 = 2
	winZipAESVendorID = "AE"
	aesStrength256    = 3
	aesSaltLen256     = 16
	aesKeyLen256      = 32
	aesMacLen         = 10
	zipFlagEncrypted  = 1 << 0
	zipFlagUTF8       = 1 << 11
	zipVersionAES     = 51
	zipVersionZIP64   = 45
	zipStreamBufSize  = 32 * 1024
)

// ZIP64 阈值：字段值 >= 阈值时改用 0xFFFFFFFF 哨兵 + ZIP64 extra。
// 测试可临时调小以在少量数据上覆盖 ZIP64 路径；默认是规范上限。
var (
	zip64Threshold      uint64 = 0xFFFFFFFF
	zip64CountThreshold uint64 = 0xFFFF
)

type zipEntry struct {
	name          string
	modTime       time.Time
	mode          os.FileMode
	isDir         bool
	headerOffset  uint64
	flags         uint16
	method        uint16
	crc32         uint32
	compressed    uint64
	uncompressed  uint64
	externalAttrs uint32
	createSystem  byte
	centralExtra  []byte
}

// buildEncryptedZip 把 srcDir 整棵打包为 WinZip AES-256 加密 zip（AE-2，Deflate）。
// 失败时删除半成品输出。
func buildEncryptedZip(srcDir, outputPath, passphrase string) (size int64, err error) {
	if passphrase == "" {
		return 0, errors.New("passphrase is empty")
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return 0, err
	}
	files := make([]string, 0)
	err = filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return 0, err
	}
	out, err := os.OpenFile(outputPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	success := false
	defer func() {
		if !success {
			_ = out.Close()
			_ = os.Remove(outputPath)
		}
	}()
	var cd bytes.Buffer
	entries := uint64(0)
	for _, path := range files {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return 0, err
		}
		arcname := filepath.ToSlash(rel)
		offset, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return 0, err
		}
		entry, err := writeEncryptedEntryStream(out, arcname, info, path, passphrase, uint64(offset))
		if err != nil {
			return 0, err
		}
		if _, err := writeCentralEntry(&cd, entry); err != nil {
			return 0, err
		}
		entries++
	}
	cdOffset, err := out.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	cdSize := uint64(cd.Len())
	if _, err := out.Write(cd.Bytes()); err != nil {
		return 0, err
	}
	needZip64EOCD := entries >= zip64CountThreshold || cdSize >= zip64Threshold || uint64(cdOffset) >= zip64Threshold
	if needZip64EOCD {
		z64Offset, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return 0, err
		}
		var rec [56]byte
		binary.LittleEndian.PutUint32(rec[0:4], 0x06064b50)
		binary.LittleEndian.PutUint64(rec[4:12], 44)
		binary.LittleEndian.PutUint16(rec[12:14], zipVersionZIP64)
		binary.LittleEndian.PutUint16(rec[14:16], zipVersionZIP64)
		binary.LittleEndian.PutUint32(rec[16:20], 0) // number of this disk
		binary.LittleEndian.PutUint32(rec[20:24], 0) // disk with start of central directory
		binary.LittleEndian.PutUint64(rec[24:32], entries)
		binary.LittleEndian.PutUint64(rec[32:40], entries)
		binary.LittleEndian.PutUint64(rec[40:48], cdSize)
		binary.LittleEndian.PutUint64(rec[48:56], uint64(cdOffset))
		if _, err := out.Write(rec[:]); err != nil {
			return 0, err
		}
		var loc [20]byte
		binary.LittleEndian.PutUint32(loc[0:4], 0x07064b50)
		binary.LittleEndian.PutUint32(loc[4:8], 0)
		binary.LittleEndian.PutUint64(loc[8:16], uint64(z64Offset))
		binary.LittleEndian.PutUint32(loc[16:20], 1)
		if _, err := out.Write(loc[:]); err != nil {
			return 0, err
		}
	}
	var eocd [22]byte
	binary.LittleEndian.PutUint32(eocd[0:4], 0x06054b50)
	binary.LittleEndian.PutUint16(eocd[4:6], 0)
	binary.LittleEndian.PutUint16(eocd[6:8], 0)
	count16 := uint16(entries)
	if entries >= zip64CountThreshold {
		count16 = 0xFFFF
	}
	binary.LittleEndian.PutUint16(eocd[8:10], count16)
	binary.LittleEndian.PutUint16(eocd[10:12], count16)
	cdSize32 := uint32(cdSize)
	if cdSize >= zip64Threshold {
		cdSize32 = 0xFFFFFFFF
	}
	cdOffset32 := uint32(cdOffset)
	if uint64(cdOffset) >= zip64Threshold {
		cdOffset32 = 0xFFFFFFFF
	}
	binary.LittleEndian.PutUint32(eocd[12:16], cdSize32)
	binary.LittleEndian.PutUint32(eocd[16:20], cdOffset32)
	if _, err := out.Write(eocd[:]); err != nil {
		return 0, err
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	st, err := os.Stat(outputPath)
	if err != nil {
		return 0, err
	}
	success = true
	return st.Size(), nil
}

// writeEncryptedEntryStream 流式压缩/加密单个文件到临时 spool，再写 local header + 数据。
// 测试故障注入点：非 nil 时在读取每个源文件前调用，返回错误即中止并清理半成品。
var zipEntryBeforeRead func(path string) error

func writeEncryptedEntryStream(out *os.File, name string, info os.FileInfo, srcPath, passphrase string, headerOffset uint64) (*zipEntry, error) {
	salt := make([]byte, aesSaltLen256)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	keys := deriveAESKeys([]byte(passphrase), salt, aesKeyLen256)
	encKey := keys[:aesKeyLen256]
	macKey := keys[aesKeyLen256 : 2*aesKeyLen256]
	pwdVerify := keys[2*aesKeyLen256 : 2*aesKeyLen256+2]
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}

	spool, err := os.CreateTemp(filepath.Dir(out.Name()), ".zipentry-*.tmp")
	if err != nil {
		return nil, err
	}
	spoolName := spool.Name()
	spoolClosed := false
	defer func() {
		if !spoolClosed {
			_ = spool.Close()
		}
		_ = os.Remove(spoolName)
	}()
	if _, err := spool.Write(salt); err != nil {
		return nil, err
	}
	if _, err := spool.Write(pwdVerify); err != nil {
		return nil, err
	}
	if zipEntryBeforeRead != nil {
		if err := zipEntryBeforeRead(srcPath); err != nil {
			return nil, err
		}
	}

	enc := &zipEncryptWriter{
		dst: spool,
		ctr: newWinZipCTR(block),
		mac: hmac.New(sha1.New, macKey),
		buf: make([]byte, zipStreamBufSize),
	}
	zw, err := flate.NewWriter(enc, flate.DefaultCompression)
	if err != nil {
		return nil, err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, zipStreamBufSize)
	var rawSize uint64
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := zw.Write(buf[:n]); werr != nil {
				_ = in.Close()
				_ = zw.Close()
				return nil, werr
			}
			rawSize += uint64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = in.Close()
			_ = zw.Close()
			return nil, rerr
		}
	}
	_ = in.Close()
	if err := zw.Close(); err != nil {
		return nil, err
	}
	macSum := enc.mac.Sum(nil)[:aesMacLen]
	if _, err := spool.Write(macSum); err != nil {
		return nil, err
	}
	compressedSize := uint64(aesSaltLen256 + 2 + enc.total + aesMacLen)
	rawOff, err := spool.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	if uint64(rawOff) != compressedSize {
		return nil, errors.New("zip: spool size mismatch")
	}

	useZIP64 := compressedSize >= zip64Threshold || rawSize >= zip64Threshold
	extra := make([]byte, 0, 11+20)
	extra = append(extra, buildAESExtra()...)
	if useZIP64 {
		var z [20]byte
		binary.LittleEndian.PutUint16(z[0:2], zip64ExtraID)
		binary.LittleEndian.PutUint16(z[2:4], 16)
		binary.LittleEndian.PutUint64(z[4:12], rawSize)
		binary.LittleEndian.PutUint64(z[12:20], compressedSize)
		extra = append(extra, z[:]...)
	}
	dosTime, dosDate := timeToDOS(info.ModTime())
	flags := uint16(zipFlagEncrypted)
	if !isASCII(name) {
		flags |= zipFlagUTF8
	}
	compressed32 := uint32(compressedSize)
	if useZIP64 {
		compressed32 = 0xFFFFFFFF
	}
	uncompressed32 := uint32(rawSize)
	if useZIP64 {
		uncompressed32 = 0xFFFFFFFF
	}
	var local bytes.Buffer
	le := func(v any) { _ = binary.Write(&local, binary.LittleEndian, v) }
	le(uint32(0x04034b50))
	le(uint16(zipVersionAES)) // version needed: WinZip AES 5.1 (>= ZIP64 4.5)
	le(flags)
	le(uint16(zipMethodWinZipAE))
	le(dosTime)
	le(dosDate)
	le(uint32(0)) // CRC=0 (AE-2)
	le(compressed32)
	le(uncompressed32)
	le(uint16(len(name)))
	le(uint16(len(extra)))
	local.WriteString(name)
	local.Write(extra)
	if _, err := out.Write(local.Bytes()); err != nil {
		return nil, err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	copyBuf := make([]byte, zipStreamBufSize)
	if _, err := io.CopyBuffer(out, spool, copyBuf); err != nil {
		return nil, err
	}
	if err := spool.Close(); err != nil {
		return nil, err
	}
	spoolClosed = true

	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	external := uint32(mode&0xFFFF) << 16
	return &zipEntry{
		name: name, modTime: info.ModTime(), mode: mode,
		headerOffset: headerOffset, flags: flags, method: zipMethodWinZipAE,
		crc32: 0, compressed: compressedSize, uncompressed: rawSize,
		externalAttrs: external, createSystem: 3,
	}, nil
}

func buildAESExtra() []byte {
	extra := make([]byte, 11)
	binary.LittleEndian.PutUint16(extra[0:2], winZipAESExtraID)
	binary.LittleEndian.PutUint16(extra[2:4], 7)
	binary.LittleEndian.PutUint16(extra[4:6], winZipAESVersion2)
	copy(extra[6:8], winZipAESVendorID)
	extra[8] = aesStrength256
	binary.LittleEndian.PutUint16(extra[9:11], zipMethodDeflate)
	return extra
}

func writeCentralEntry(buf *bytes.Buffer, e *zipEntry) (bool, error) {
	dosTime, dosDate := timeToDOS(e.modTime)
	extra := make([]byte, 0, 11+28)
	extra = append(extra, buildAESExtra()...)
	needU := e.uncompressed >= zip64Threshold
	needC := e.compressed >= zip64Threshold
	needO := e.headerOffset >= zip64Threshold
	zip64 := needU || needC || needO
	if zip64 {
		body := make([]byte, 0, 24)
		var tmp [8]byte
		if needU {
			binary.LittleEndian.PutUint64(tmp[:], e.uncompressed)
			body = append(body, tmp[:]...)
		}
		if needC {
			binary.LittleEndian.PutUint64(tmp[:], e.compressed)
			body = append(body, tmp[:]...)
		}
		if needO {
			binary.LittleEndian.PutUint64(tmp[:], e.headerOffset)
			body = append(body, tmp[:]...)
		}
		var hdr [4]byte
		binary.LittleEndian.PutUint16(hdr[0:2], zip64ExtraID)
		binary.LittleEndian.PutUint16(hdr[2:4], uint16(len(body)))
		extra = append(extra, hdr[:]...)
		extra = append(extra, body...)
	}
	le := func(v any) { _ = binary.Write(buf, binary.LittleEndian, v) }
	le(uint32(0x02014b50))
	le(uint16(uint16(e.createSystem)<<8 | 20)) // version made by
	le(uint16(zipVersionAES))                  // version needed
	le(e.flags)
	le(e.method)
	le(dosTime)
	le(dosDate)
	le(e.crc32)
	compressed32 := uint32(e.compressed)
	if needC {
		compressed32 = 0xFFFFFFFF
	}
	uncompressed32 := uint32(e.uncompressed)
	if needU {
		uncompressed32 = 0xFFFFFFFF
	}
	le(compressed32)
	le(uncompressed32)
	le(uint16(len(e.name)))
	le(uint16(len(extra)))
	le(uint16(0)) // comment len
	le(uint16(0)) // disk start
	le(uint16(0)) // internal attrs
	le(e.externalAttrs)
	offset32 := uint32(e.headerOffset)
	if needO {
		offset32 = 0xFFFFFFFF
	}
	le(offset32)
	buf.WriteString(e.name)
	buf.Write(extra)
	return zip64, nil
}

func timeToDOS(t time.Time) (uint16, uint16) {
	t = t.Local()
	year := t.Year()
	if year < 1980 {
		return 0, 1<<5 | 1
	}
	if year > 2107 {
		year = 2107
	}
	dosTime := uint16(t.Hour()<<11 | t.Minute()<<5 | t.Second()/2)
	dosDate := uint16((year-1980)<<9 | int(t.Month())<<5 | t.Day())
	return dosTime, dosDate
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// deriveAESKeys 是 PBKDF2-HMAC-SHA1(password, salt, 1000, 2*keyLen+2)。
func deriveAESKeys(password, salt []byte, keyLen int) []byte {
	dkLen := 2*keyLen + 2
	out := make([]byte, 0, dkLen)
	iterations := 1000
	for blockIndex := uint32(1); len(out) < dkLen; blockIndex++ {
		mac := hmac.New(sha1.New, password)
		mac.Write(salt)
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], blockIndex)
		mac.Write(idx[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:dkLen]
}

// winZipCTR 是 WinZip AES-CTR 流：128 位小端计数器从 1 开始递增。
type winZipCTR struct {
	block     cipher.Block
	counter   [16]byte
	keystream [16]byte
	ksPos     int
}

func newWinZipCTR(block cipher.Block) *winZipCTR {
	c := &winZipCTR{block: block, ksPos: 16}
	c.counter[0] = 1 // initial_value=1, little-endian
	return c
}

func (c *winZipCTR) xorKeyStream(dst, src []byte) {
	for len(src) > 0 {
		if c.ksPos == 16 {
			c.block.Encrypt(c.keystream[:], c.counter[:])
			for i := range 16 {
				c.counter[i]++
				if c.counter[i] != 0 {
					break
				}
			}
			c.ksPos = 0
		}
		n := min(16-c.ksPos, len(src))
		for i := range n {
			dst[i] = src[i] ^ c.keystream[c.ksPos+i]
		}
		c.ksPos += n
		dst = dst[n:]
		src = src[n:]
	}
}

type zipEncryptWriter struct {
	dst   io.Writer
	ctr   *winZipCTR
	mac   hash.Hash
	buf   []byte
	total uint64
}

func (w *zipEncryptWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), len(w.buf))
		w.ctr.xorKeyStream(w.buf[:n], p[:n])
		if _, err := w.dst.Write(w.buf[:n]); err != nil {
			return written, err
		}
		_, _ = w.mac.Write(w.buf[:n])
		w.total += uint64(n)
		written += n
		p = p[n:]
	}
	return written, nil
}

type zipDecryptReader struct {
	src      io.Reader
	ctr      *winZipCTR
	mac      hash.Hash
	expected []byte
	done     bool
	verified bool
	endErr   error
}

func (r *zipDecryptReader) verify() error {
	if r.verified {
		return r.endErr
	}
	r.verified = true
	sum := r.mac.Sum(nil)[:aesMacLen]
	if subtle.ConstantTimeCompare(sum, r.expected) != 1 {
		r.endErr = errors.New("bad HMAC check for file")
	}
	return r.endErr
}

func (r *zipDecryptReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.done {
		if r.endErr != nil {
			return 0, r.endErr
		}
		return 0, io.EOF
	}
	n, err := r.src.Read(p)
	if n > 0 {
		_, _ = r.mac.Write(p[:n])
		r.ctr.xorKeyStream(p[:n], p[:n])
		if err != nil {
			r.done = true
			if err == io.EOF {
				_ = r.verify()
			} else {
				r.endErr = err
			}
		}
		return n, nil
	}
	if err != nil {
		r.done = true
		if err == io.EOF {
			_ = r.verify()
		} else {
			r.endErr = err
		}
		if r.endErr != nil {
			return 0, r.endErr
		}
		return 0, io.EOF
	}
	return 0, nil
}

// Finish 排空剩余密文并确保 HMAC 已验证。
func (r *zipDecryptReader) Finish() error {
	if r.done {
		return r.endErr
	}
	var buf [4096]byte
	for {
		_, err := r.Read(buf[:])
		if err == io.EOF {
			return r.endErr
		}
		if err != nil {
			return err
		}
	}
}

// extractZip 解 zip（支持 WinZip AES 加密、不加密普通条目与 ZIP64）到 dstDir，带路径穿越防护。
// 任何失败清理临时文件与本次已写出的目标文件。
func extractZip(zipPath, dstDir, passphrase string) (err error) {
	f, err := os.Open(zipPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	fileSize := st.Size()
	entries, err := parseCentralDirectory(f, fileSize)
	if err != nil {
		return err
	}
	var totalDeclared uint64
	for _, e := range entries {
		if strings.HasSuffix(e.name, "/") {
			continue
		}
		if e.uncompressed > math.MaxInt64-1-totalDeclared {
			return errors.New("zip: total uncompressed size too large")
		}
		totalDeclared += e.uncompressed
	}
	if got, free := diskFreeAvailable(dstDir); got && totalDeclared > 0 && uint64(free) < totalDeclared {
		return fmt.Errorf("zip: insufficient disk space: need %d bytes, free %d", totalDeclared, free)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	created := make([]string, 0, len(entries))
	defer func() {
		if err != nil {
			for _, c := range slices.Backward(created) {
				_ = os.Remove(c)
			}
		}
	}()
	for _, e := range entries {
		target, terr := safeZipTarget(dstDir, e.name)
		if terr != nil {
			return terr
		}
		if strings.HasSuffix(e.name, "/") || (e.externalAttrs != 0 && e.createSystem == 3 && e.externalAttrs&0x10 != 0) {
			if merr := os.MkdirAll(target, 0o755); merr != nil {
				return merr
			}
			continue
		}
		if merr := os.MkdirAll(filepath.Dir(target), 0o755); merr != nil {
			return merr
		}
		if xerr := extractZipEntry(f, fileSize, e, target, passphrase); xerr != nil {
			return fmt.Errorf("extract %s: %w", e.name, xerr)
		}
		created = append(created, target)
	}
	return nil
}

func safeZipTarget(dstDir, name string) (string, error) {
	clean := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(clean, "/") || (len(clean) >= 2 && clean[1] == ':') {
		return "", fmt.Errorf("unsafe zip path: %s", name)
	}
	parts := strings.Split(clean, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", fmt.Errorf("unsafe zip path: %s", name)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("empty zip path")
	}
	return filepath.Join(append([]string{dstDir}, out...)...), nil
}

// parseCentralDirectory 从文件尾部解析 EOCD（含 ZIP64 locator/EOCD64）与中央目录。
func parseCentralDirectory(file *os.File, fileSize int64) ([]*zipEntry, error) {
	if fileSize < 22 {
		return nil, errors.New("zip: end of central directory not found")
	}
	tailLen := min(int64(22+0xFFFF), fileSize)
	tail := make([]byte, tailLen)
	if _, err := file.ReadAt(tail, fileSize-tailLen); err != nil {
		return nil, err
	}
	eocdRel := -1
	for i := len(tail) - 22; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:i+4]) != 0x06054b50 {
			continue
		}
		commentLen := int(binary.LittleEndian.Uint16(tail[i+20 : i+22]))
		if i+22+commentLen == len(tail) {
			eocdRel = i
			break
		}
	}
	if eocdRel < 0 {
		return nil, errors.New("zip: end of central directory not found")
	}
	eocd := tail[eocdRel:]
	diskNo := binary.LittleEndian.Uint16(eocd[4:6])
	cdStartDisk := binary.LittleEndian.Uint16(eocd[6:8])
	if diskNo != 0 || cdStartDisk != 0 {
		return nil, errors.New("zip: multi-volume archives are not supported")
	}
	countDisk := uint64(binary.LittleEndian.Uint16(eocd[8:10]))
	countTotal := uint64(binary.LittleEndian.Uint16(eocd[10:12]))
	cdSize := uint64(binary.LittleEndian.Uint32(eocd[12:16]))
	cdOffset := uint64(binary.LittleEndian.Uint32(eocd[16:20]))
	needZip64 := countDisk == 0xFFFF || countTotal == 0xFFFF || cdSize == 0xFFFFFFFF || cdOffset == 0xFFFFFFFF
	if needZip64 {
		eocdAbs := fileSize - tailLen + int64(eocdRel)
		locOff := eocdAbs - 20
		if locOff < 0 {
			return nil, errors.New("zip: ZIP64 end of central directory locator not found")
		}
		var loc [20]byte
		if _, err := file.ReadAt(loc[:], locOff); err != nil {
			return nil, err
		}
		if binary.LittleEndian.Uint32(loc[0:4]) != 0x07064b50 {
			return nil, errors.New("zip: ZIP64 end of central directory locator not found")
		}
		z64Disk := binary.LittleEndian.Uint32(loc[4:8])
		z64Off := binary.LittleEndian.Uint64(loc[8:16])
		totalDisks := binary.LittleEndian.Uint32(loc[16:20])
		if z64Disk != 0 || totalDisks != 1 {
			return nil, errors.New("zip: multi-volume archives are not supported")
		}
		if z64Off > uint64(fileSize) || uint64(fileSize)-z64Off < 56 {
			return nil, errors.New("zip: ZIP64 end of central directory truncated")
		}
		var rec [56]byte
		if _, err := file.ReadAt(rec[:], int64(z64Off)); err != nil {
			return nil, err
		}
		if binary.LittleEndian.Uint32(rec[0:4]) != 0x06064b50 {
			return nil, errors.New("zip: bad ZIP64 end of central directory record")
		}
		recSize := binary.LittleEndian.Uint64(rec[4:12])
		if recSize < 44 || z64Off+12+recSize > uint64(fileSize) {
			return nil, errors.New("zip: corrupt ZIP64 end of central directory record")
		}
		if binary.LittleEndian.Uint32(rec[16:20]) != 0 || binary.LittleEndian.Uint32(rec[20:24]) != 0 {
			return nil, errors.New("zip: multi-volume archives are not supported")
		}
		countDisk = binary.LittleEndian.Uint64(rec[24:32])
		countTotal = binary.LittleEndian.Uint64(rec[32:40])
		cdSize = binary.LittleEndian.Uint64(rec[40:48])
		cdOffset = binary.LittleEndian.Uint64(rec[48:56])
	}
	if countDisk != countTotal {
		return nil, errors.New("zip: multi-volume archives are not supported")
	}
	if cdOffset > uint64(fileSize) || cdSize > uint64(fileSize)-cdOffset {
		return nil, errors.New("zip: corrupt central directory bounds")
	}
	if countTotal > uint64(cdSize)/46+1 {
		return nil, errors.New("zip: corrupt central directory entry count")
	}
	entries := make([]*zipEntry, 0, int(countTotal))
	sr := io.NewSectionReader(file, int64(cdOffset), int64(cdSize))
	br := bufio.NewReaderSize(sr, 32*1024)
	var hdr [46]byte
	for i := uint64(0); i < countTotal; i++ {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, errors.New("zip: bad central directory header")
		}
		if binary.LittleEndian.Uint32(hdr[0:4]) != 0x02014b50 {
			return nil, errors.New("zip: bad central directory header")
		}
		madeBy := binary.LittleEndian.Uint16(hdr[4:6])
		flags := binary.LittleEndian.Uint16(hdr[8:10])
		method := binary.LittleEndian.Uint16(hdr[10:12])
		dosTime := binary.LittleEndian.Uint16(hdr[12:14])
		dosDate := binary.LittleEndian.Uint16(hdr[14:16])
		crc := binary.LittleEndian.Uint32(hdr[16:20])
		compressed32 := binary.LittleEndian.Uint32(hdr[20:24])
		uncompressed32 := binary.LittleEndian.Uint32(hdr[24:28])
		nameLen := int(binary.LittleEndian.Uint16(hdr[28:30]))
		extraLen := int(binary.LittleEndian.Uint16(hdr[30:32]))
		commentLen := int(binary.LittleEndian.Uint16(hdr[32:34]))
		diskStart := binary.LittleEndian.Uint16(hdr[34:36])
		external := binary.LittleEndian.Uint32(hdr[38:42])
		headerOff32 := binary.LittleEndian.Uint32(hdr[42:46])
		name := make([]byte, nameLen)
		if _, err := io.ReadFull(br, name); err != nil {
			return nil, errors.New("zip: central directory entry truncated")
		}
		extra := make([]byte, extraLen)
		if _, err := io.ReadFull(br, extra); err != nil {
			return nil, errors.New("zip: central directory entry truncated")
		}
		if commentLen > 0 {
			if _, err := io.CopyN(io.Discard, br, int64(commentLen)); err != nil {
				return nil, errors.New("zip: central directory entry truncated")
			}
		}
		compressed := uint64(compressed32)
		uncompressed := uint64(uncompressed32)
		headerOff := uint64(headerOff32)
		needU := uncompressed32 == 0xFFFFFFFF
		needC := compressed32 == 0xFFFFFFFF
		needO := headerOff32 == 0xFFFFFFFF
		needD := diskStart == 0xFFFF
		if needU || needC || needO || needD {
			if err := parseZip64Extra(extra, needU, needC, needO, needD, &uncompressed, &compressed, &headerOff, &diskStart); err != nil {
				return nil, err
			}
		}
		if diskStart != 0 {
			return nil, errors.New("zip: multi-volume archives are not supported")
		}
		if headerOff > uint64(fileSize) {
			return nil, errors.New("zip: corrupt central directory bounds")
		}
		entries = append(entries, &zipEntry{
			name: string(name), flags: flags, method: method, crc32: crc,
			compressed: compressed, uncompressed: uncompressed,
			externalAttrs: external, createSystem: byte(madeBy >> 8),
			headerOffset: headerOff,
			modTime:      dosToTime(dosDate, dosTime),
			centralExtra: extra,
		})
	}
	return entries, nil
}

func parseZip64Extra(extra []byte, needU, needC, needO, needD bool, uncompressed, compressed, headerOff *uint64, diskStart *uint16) error {
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		size := int(binary.LittleEndian.Uint16(extra[2:4]))
		if 4+size > len(extra) {
			return errors.New("zip: corrupt extra field")
		}
		body := extra[4 : 4+size]
		if id == zip64ExtraID {
			pos := 0
			take := func(n int) ([]byte, bool) {
				if pos+n > len(body) {
					return nil, false
				}
				b := body[pos : pos+n]
				pos += n
				return b, true
			}
			if needU {
				b, ok := take(8)
				if !ok {
					return errors.New("zip: corrupt ZIP64 extra field")
				}
				*uncompressed = binary.LittleEndian.Uint64(b)
			}
			if needC {
				b, ok := take(8)
				if !ok {
					return errors.New("zip: corrupt ZIP64 extra field")
				}
				*compressed = binary.LittleEndian.Uint64(b)
			}
			if needO {
				b, ok := take(8)
				if !ok {
					return errors.New("zip: corrupt ZIP64 extra field")
				}
				*headerOff = binary.LittleEndian.Uint64(b)
			}
			if needD {
				b, ok := take(4)
				if !ok {
					return errors.New("zip: corrupt ZIP64 extra field")
				}
				if binary.LittleEndian.Uint32(b) != 0 {
					*diskStart = 1
				} else {
					*diskStart = 0
				}
			}
			return nil
		}
		extra = extra[4+size:]
	}
	return errors.New("zip: missing ZIP64 extra field")
}

func dosToTime(date, tm uint16) time.Time {
	year := int(date>>9) + 1980
	month := time.Month((date >> 5) & 0xF)
	day := int(date & 0x1F)
	hour := int(tm >> 11)
	minute := int((tm >> 5) & 0x3F)
	sec := int(tm&0x1F) * 2
	if month < 1 || month > 12 {
		month = 1
	}
	if day < 1 {
		day = 1
	}
	return time.Date(year, month, day, hour, minute, sec, 0, time.Local)
}

// extractZipEntry 流式解密/解压单个 entry 到 target 临时文件，校验后 rename。
func extractZipEntry(file *os.File, fileSize int64, e *zipEntry, target, passphrase string) error {
	if e.headerOffset >= uint64(fileSize) || uint64(fileSize)-e.headerOffset < 30 {
		return errors.New("bad local file header")
	}
	var lh [30]byte
	if _, err := file.ReadAt(lh[:], int64(e.headerOffset)); err != nil {
		return err
	}
	if binary.LittleEndian.Uint32(lh[0:4]) != 0x04034b50 {
		return errors.New("bad local file header")
	}
	localMethod := binary.LittleEndian.Uint16(lh[8:10])
	nameLen := int(binary.LittleEndian.Uint16(lh[26:28]))
	extraLen := int(binary.LittleEndian.Uint16(lh[28:30]))
	dataStart := e.headerOffset + 30 + uint64(nameLen) + uint64(extraLen)
	if dataStart > uint64(fileSize) {
		return errors.New("truncated local header")
	}
	extra := make([]byte, extraLen)
	if extraLen > 0 {
		if _, err := file.ReadAt(extra, int64(e.headerOffset)+30+int64(nameLen)); err != nil {
			return errors.New("truncated local header")
		}
	}
	method := e.method
	if method == 0 && localMethod != 0 {
		method = localMethod
	}
	if e.compressed > uint64(fileSize)-dataStart {
		return errors.New("truncated compressed data")
	}
	aeVersion, strength, actualMethod, hasAE, err := parseAESExtra(extra)
	if err != nil {
		return err
	}
	if !hasAE {
		aeVersion, strength, actualMethod, hasAE, err = parseAESExtra(e.centralExtra)
		if err != nil {
			return err
		}
	}
	if e.flags&zipFlagEncrypted != 0 && method != zipMethodWinZipAE && !hasAE {
		return errors.New("encrypted zip without AES is not supported")
	}
	if method == zipMethodWinZipAE && !hasAE {
		return errors.New("AES extra missing")
	}

	var (
		plainReader io.Reader
		decReader   *zipDecryptReader
		compression = method
	)
	compSize := e.compressed
	if method == zipMethodWinZipAE || hasAE {
		if passphrase == "" {
			return errors.New("file is encrypted and requires a password")
		}
		if aeVersion != winZipAESVersion1 && aeVersion != winZipAESVersion2 {
			return fmt.Errorf("unsupported AES version %d", aeVersion)
		}
		keyLen, saltLen := 32, 16
		switch strength {
		case 1:
			keyLen, saltLen = 16, 8
		case 2:
			keyLen, saltLen = 24, 12
		case 3:
			keyLen, saltLen = 32, 16
		default:
			return errors.New("unsupported AES strength")
		}
		if compSize < uint64(saltLen+2+aesMacLen) {
			return errors.New("encrypted entry too short")
		}
		dataReader := io.NewSectionReader(file, int64(dataStart), int64(compSize))
		salt := make([]byte, saltLen)
		if _, err := io.ReadFull(dataReader, salt); err != nil {
			return errors.New("encrypted entry too short")
		}
		pwdVerify := make([]byte, 2)
		if _, err := io.ReadFull(dataReader, pwdVerify); err != nil {
			return errors.New("encrypted entry too short")
		}
		keys := deriveAESKeys([]byte(passphrase), salt, keyLen)
		encKey := keys[:keyLen]
		macKey := keys[keyLen : 2*keyLen]
		verify := keys[2*keyLen : 2*keyLen+2]
		if subtle.ConstantTimeCompare(verify, pwdVerify) != 1 {
			return errors.New("bad password for file")
		}
		cipherLen := compSize - uint64(saltLen) - 2 - aesMacLen
		ctReader := io.NewSectionReader(file, int64(dataStart)+int64(saltLen)+2, int64(cipherLen))
		macExpected := make([]byte, aesMacLen)
		macOff := int64(dataStart) + int64(saltLen) + 2 + int64(cipherLen)
		if _, err := file.ReadAt(macExpected, macOff); err != nil {
			return errors.New("encrypted entry too short")
		}
		block, err := aes.NewCipher(encKey)
		if err != nil {
			return err
		}
		decReader = &zipDecryptReader{
			src:      ctReader,
			ctr:      newWinZipCTR(block),
			mac:      hmac.New(sha1.New, macKey),
			expected: macExpected,
		}
		plainReader = decReader
		compression = actualMethod
	} else {
		plainReader = io.NewSectionReader(file, int64(dataStart), int64(compSize))
	}

	if compression != zipMethodStore && compression != zipMethodDeflate {
		return fmt.Errorf("unsupported compression method %d", compression)
	}
	if e.uncompressed > math.MaxInt64-1 {
		return errors.New("declared uncompressed size too large")
	}
	var decompressed io.Reader = plainReader
	if compression == zipMethodDeflate {
		fr := flate.NewReader(plainReader)
		defer fr.Close()
		decompressed = fr
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".extract-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	limit := int64(e.uncompressed) + 1
	crc := crc32.NewIEEE()
	dst := io.MultiWriter(tmp, crc)
	copyBuf := make([]byte, zipStreamBufSize)
	n, err := io.CopyBuffer(dst, io.LimitReader(decompressed, limit), copyBuf)
	if err != nil {
		return err
	}
	if decReader != nil {
		if ferr := decReader.Finish(); ferr != nil {
			return ferr
		}
	}
	if uint64(n) > e.uncompressed {
		return fmt.Errorf("uncompressed size exceeds declared size (%d)", e.uncompressed)
	}
	if uint64(n) != e.uncompressed {
		return fmt.Errorf("uncompressed size mismatch: got %d, want %d", n, e.uncompressed)
	}
	checkCRC := true
	if method == zipMethodWinZipAE || hasAE {
		if aeVersion == winZipAESVersion2 {
			checkCRC = false
		}
	}
	if checkCRC && crc.Sum32() != e.crc32 {
		return fmt.Errorf("CRC32 mismatch: got %08x, want %08x", crc.Sum32(), e.crc32)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if e.externalAttrs != 0 && e.createSystem == 3 {
		if m := os.FileMode((e.externalAttrs >> 16) & 0o777); m != 0 {
			mode = m
		}
	}
	_ = os.Chmod(tmpName, mode)
	if err := os.Rename(tmpName, target); err != nil {
		// Windows 不允许 rename 覆盖已存在目标。
		if rmErr := os.Remove(target); rmErr == nil {
			if err2 := os.Rename(tmpName, target); err2 == nil {
				committed = true
				return nil
			}
		}
		return err
	}
	committed = true
	return nil
}

func parseAESExtra(extra []byte) (version uint16, strength byte, actualMethod uint16, ok bool, err error) {
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		size := int(binary.LittleEndian.Uint16(extra[2:4]))
		if 4+size > len(extra) {
			return 0, 0, 0, false, errors.New("corrupt extra field")
		}
		body := extra[4 : 4+size]
		if id == winZipAESExtraID {
			if size != 7 {
				return 0, 0, 0, false, fmt.Errorf("corrupt AES extra field (size=%d)", size)
			}
			version = binary.LittleEndian.Uint16(body[0:2])
			if string(body[2:4]) != winZipAESVendorID {
				return 0, 0, 0, false, errors.New("unsupported AES vendor")
			}
			strength = body[4]
			actualMethod = binary.LittleEndian.Uint16(body[5:7])
			return version, strength, actualMethod, true, nil
		}
		extra = extra[4+size:]
	}
	return 0, 0, 0, false, nil
}
