package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

const (
	// PATPrefix 让用户与 secret scanner 能识别 BeeCount MCP 令牌，路由层也靠它分流。
	PATPrefix = "bcmcp_"
	// PATRandomBytes 与上游 secrets.token_urlsafe(32) 对齐：32 字节随机数、256 bit 熵。
	PATRandomBytes = 32
	// PATDisplayPrefixLen 是列表展示的前缀长度（含 PATPrefix），足够区分多个令牌但不泄露主体。
	PATDisplayPrefixLen = 14
)

// GeneratedPAT 是一次生成的 PAT 明文、入库哈希与展示前缀。明文只应返回给用户一次。
type GeneratedPAT struct {
	Token  string
	Hash   string
	Prefix string
}

// GeneratePAT 生成 `bcmcp_` + 32 字节随机数的 base64url 无填充令牌，并给出 sha256 hex
// 与展示前缀。storedHash 用于按哈希查库，比较时走 VerifyPAT 的常数时间路径。
func GeneratePAT() (GeneratedPAT, error) {
	raw := make([]byte, PATRandomBytes)
	if _, err := rand.Read(raw); err != nil {
		return GeneratedPAT{}, fmt.Errorf("auth: generate PAT randomness: %w", err)
	}
	token := PATPrefix + base64.RawURLEncoding.EncodeToString(raw)
	return GeneratedPAT{
		Token:  token,
		Hash:   HashToken(token),
		Prefix: token[:PATDisplayPrefixLen],
	}, nil
}

// LooksLikePAT 只做前缀判断，不验证真伪；上游用它决定 Authorization 走哪条校验路径。
func LooksLikePAT(token string) bool {
	return strings.HasPrefix(token, PATPrefix)
}

// HashToken 是上游 hash_token：UTF-8 字节的 sha256 小写 hex。PAT 与 refresh token 入库都用它。
//
// PAT 不走慢哈希，因为明文本身已有 256 bit 熵且每次请求都要校验；抗暴力破解靠熵而不是轮数。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// VerifyPAT 以常数时间比较「明文哈希」与库里的哈希，防止通过响应时间逐字节猜测。
// hmac.Equal 对长度不同也安全，空/畸形 storedHash 只会返回 false。
func VerifyPAT(providedToken, storedHash string) bool {
	return hmac.Equal([]byte(HashToken(providedToken)), []byte(storedHash))
}
