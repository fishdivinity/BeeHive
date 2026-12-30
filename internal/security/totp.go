package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// TOTPDigits 是 TOTP 验证码位数。
	TOTPDigits = 6
	// TOTPPeriod 是 TOTP 时间步长（秒）。
	TOTPPeriod = 30
	// TOTPValidWindow 对应 pyotp 的 valid_window=1：接受当前
	// 30 秒步长前后各一个步长。
	TOTPValidWindow = 1
	// DefaultTOTPIssuer 是 settings.totp_issuer_name 的上游默认值。
	DefaultTOTPIssuer = "BeeCount"
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret 返回 32 个字符的 base32 密钥（160 位），
// 与 pyotp.random_base32() 的默认字母表和长度一致。
func GenerateTOTPSecret() (string, error) {
	// 20 个随机字节恰好编码为 32 个无填充 base32 字符。直接从
	// crypto/rand 取材，避免 pyotp 历史上的通用随机源。
	raw := make([]byte, 20)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", err
	}
	return totpBase32.EncodeToString(raw), nil
}

func decodeTOTPSecret(secret string) ([]byte, error) {
	if secret == "" {
		return nil, errors.New("security: empty TOTP secret")
	}
	// Python 的 base64.b32decode(casefold=True) 接受小写和缺失填充。
	// 仅为 Go 标准解码器补回填充。
	upper := strings.ToUpper(secret)
	if rem := len(upper) % 8; rem != 0 {
		upper += strings.Repeat("=", 8-rem)
	}
	return base32.StdEncoding.DecodeString(upper)
}

func totpCode(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := int(sum[len(sum)-1] & 0x0f)
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", TOTPDigits, value%1_000_000)
}

// GenerateTOTPCode 生成当前 6 位 TOTP 验证码。
func GenerateTOTPCode(secret string) (string, error) {
	return GenerateTOTPCodeAt(secret, time.Now())
}

// GenerateTOTPCodeAt 生成指定时刻的 6 位 TOTP 验证码。
func GenerateTOTPCodeAt(secret string, at time.Time) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", fmt.Errorf("security: invalid TOTP secret: %w", err)
	}
	unix := at.Unix()
	if unix < 0 {
		return "", errors.New("security: TOTP time must not be before Unix epoch")
	}
	return totpCode(key, uint64(unix/TOTPPeriod)), nil
}

// VerifyTOTPCode 校验当前时间的 6 位验证码。
func VerifyTOTPCode(secret, code string) bool {
	return VerifyTOTPCodeAt(secret, code, time.Now())
}

// VerifyTOTPCodeAt 在当前步长及其 ±1 相邻步长上校验 6 位验证码。
// 每个候选值都用 subtle.ConstantTimeCompare 比较，并且三个窗口
// 全部求值，而不是命中一个窗口就提前返回。
func VerifyTOTPCodeAt(secret, code string, at time.Time) bool {
	if secret == "" || code == "" {
		return false
	}
	// 镜像上游 verify_totp_code：去掉首尾空白、移除 ASCII 空格，
	// 然后要求恰好六位 ASCII 数字。
	cleaned := strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(cleaned) != TOTPDigits {
		return false
	}
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] < '0' || cleaned[i] > '9' {
			return false
		}
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return false
	}
	unix := at.Unix()
	if unix < 0 {
		return false
	}
	counter := unix / TOTPPeriod
	matched := 0
	for delta := int64(-TOTPValidWindow); delta <= TOTPValidWindow; delta++ {
		step := counter + delta
		if step < 0 {
			continue
		}
		expected := totpCode(key, uint64(step))
		matched |= subtle.ConstantTimeCompare([]byte(cleaned), []byte(expected))
	}
	return matched == 1
}

// pythonQuote 镜像 urllib.parse.quote(s, safe=safe)：RFC 3986 非保留
// 字节保持原样，safe 增加调用方允许的标点，其余字节
// （包括 UTF-8 字节）变为大写 %XX。
func pythonQuote(s, safe string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		unreserved := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~'
		if unreserved || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

// BuildOTPAuthURI 完全按上游 build_otpauth_uri 的方式生成配置 URI。
// issuer 为空时回退到 BeeCount；imageURL 为空或仅含空白时
// 省略 image 参数。
func BuildOTPAuthURI(secret, accountLabel, issuer, imageURL string) string {
	issuerName := issuer
	if issuerName == "" {
		issuerName = DefaultTOTPIssuer
	}
	label := pythonQuote(issuerName+":"+accountLabel, "")
	params := []string{
		"secret=" + secret,
		"issuer=" + pythonQuote(issuerName, ""),
		"algorithm=SHA1",
		"digits=6",
		"period=30",
	}
	if image := strings.TrimSpace(imageURL); image != "" {
		params = append(params, "image="+pythonQuote(image, ":/?&=._-"))
	}
	return "otpauth://totp/" + label + "?" + strings.Join(params, "&")
}
