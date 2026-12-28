package importdata

import (
	"bytes"
	"errors"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// ErrDecodeFailed 对应上传时 utf-8-sig 与 gbk 都解码失败（映射 IMPORT_DECODE_FAILED）。
var ErrDecodeFailed = errors.New("file is neither valid utf-8 nor gbk")

// DecodeTextBytes 对齐 upload 端点：payload.decode("utf-8-sig") → fallback decode("gbk")。
func DecodeTextBytes(payload []byte) (string, error) {
	if utf8.Valid(payload) {
		return string(bytes.TrimPrefix(payload, []byte{0xEF, 0xBB, 0xBF})), nil
	}
	decoded, err := simplifiedchinese.GBK.NewDecoder().Bytes(payload)
	if err != nil {
		return "", ErrDecodeFailed
	}
	// x/text 对无法映射的字节用 U+FFFD 替换；Python gbk 解码会抛 UnicodeDecodeError。
	text := string(decoded)
	if bytes.ContainsRune(decoded, utf8.RuneError) {
		return "", ErrDecodeFailed
	}
	return text, nil
}
