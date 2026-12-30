package security

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"strings"
)

const (
	// PATPrefix 让 BeeCount MCP 令牌便于用户和密钥扫描器识别，
	// 与上游的 "bcmcp_" 约定一致。
	PATPrefix = "bcmcp_"
	// PATRandomBytes 提供 256 位熵；无填充的 base64url
	// 在前缀之后得到 43 个字符。
	PATRandomBytes = 32
	// PATDisplayPrefixLen 包含前缀：bcmcp_ + 前 8 个随机字符。
	PATDisplayPrefixLen = 14
)

// GeneratePAT 返回 (plaintext, tokenHash, displayPrefix)。只应持久化哈希和
// 展示前缀；明文只在创建时展示一次。
func GeneratePAT() (plaintext, tokenHash, displayPrefix string, err error) {
	raw := make([]byte, PATRandomBytes)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", "", "", err
	}
	// Go 的 RawURLEncoding 等价于 Python 的 secrets.token_urlsafe(32)：
	// 先 urlsafe_b64encode，再去掉 '=' 填充。
	plaintext = PATPrefix + base64.RawURLEncoding.EncodeToString(raw)
	tokenHash = HashToken(plaintext)
	displayPrefix = plaintext[:PATDisplayPrefixLen]
	return plaintext, tokenHash, displayPrefix, nil
}

// LooksLikePAT 实现基于前缀的快速路由判断。
func LooksLikePAT(token string) bool {
	return strings.HasPrefix(token, PATPrefix)
}

// VerifyPATHash 对提交的令牌做哈希，并以常量时间与存储的
// SHA-256 十六进制摘要比较。数据库查询以及过期/撤销检查
// 由调用方负责。
func VerifyPATHash(providedToken, storedHash string) bool {
	return ConstantTimeMatch(HashToken(providedToken), storedHash)
}
