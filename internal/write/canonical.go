package write

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// CanonicalJSON 按 Python json.dumps(..., sort_keys=True, ensure_ascii=False)
// 的默认格式序列化（分隔符 ", " / ": "，非 ASCII 原样输出，浮点按 repr 规则）。
// 幂等请求指纹必须跨语言一致，否则同一请求在 Go 与 Python 下会算出不同 hash。
func CanonicalJSON(v any) ([]byte, error) {
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true
	return pyjson.Marshal(v, opts)
}

// Fingerprint 是幂等键的请求指纹：sha256(json({method, path, payload}, sort_keys=True))。
func Fingerprint(method, path string, payload any) (string, error) {
	raw, err := CanonicalJSON(map[string]any{
		"method":  method,
		"path":    path,
		"payload": payload,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
