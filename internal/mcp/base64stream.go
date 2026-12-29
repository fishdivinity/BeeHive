package mcp

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

const uploadAttachmentBase64Error = "content_base64 must be valid standard Base64, without a data URL prefix"

var errInvalidBase64 = errors.New("invalid base64 data")

// validateStandardBase64 在不分配解码结果的前提下，按标准 Base64（带填充）
// 校验原始 ASCII 字节，并返回解码后的字节数。它有意不接受空白与换行，因为
// upload_attachment 的旧校验会先拒绝空格、制表符、CR、LF；非严格解码对末尾
// 未使用位的容忍与 base64.StdEncoding.DecodeString 一致。
func validateStandardBase64(encoded []byte) (int64, bool) {
	n := len(encoded)
	if n == 0 {
		return 0, true
	}
	if n%4 != 0 {
		return 0, false
	}
	pad := 0
	if encoded[n-1] == '=' {
		pad++
		if n >= 2 && encoded[n-2] == '=' {
			pad++
		}
	}
	for i := 0; i < n-pad; i++ {
		if !isStandardBase64Byte(encoded[i]) {
			return 0, false
		}
	}
	for i := n - pad; i < n; i++ {
		if encoded[i] != '=' {
			return 0, false
		}
	}
	return int64((n/4)*3 - pad), true
}

func isStandardBase64Byte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') || c == '+' || c == '/'
}

// decodeValidatedBase64 把已通过 validateStandardBase64 的字节分块解码写入 dst。
// 输出缓冲固定为 9 KiB，不为整份附件分配解码结果；不会跳过任何空白或非法字符。
func decodeValidatedBase64(dst io.Writer, encoded []byte) error {
	const chunkSize = 12 * 1024
	var out [chunkSize / 4 * 3]byte
	for len(encoded) > 0 {
		n := min(len(encoded), chunkSize)
		decoded, err := base64.StdEncoding.Decode(out[:], encoded[:n])
		if err != nil {
			return fmt.Errorf("%w: %w", errInvalidBase64, err)
		}
		if decoded > 0 {
			if _, err := dst.Write(out[:decoded]); err != nil {
				return err
			}
		}
		encoded = encoded[n:]
	}
	return nil
}
