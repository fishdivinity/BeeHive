package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"io"
	"strings"
)

const (
	// RecoveryCodeCount 是上游默认一次生成的恢复码数量。
	RecoveryCodeCount = 10
	// RecoveryCodeBytes 是每个恢复码的随机字节数；5 字节经 base32 编码为
	// 8 个字符，再拆成上游使用的 xxxx-xxxx 形式。
	RecoveryCodeBytes = 5
)

var recoveryBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateRecoveryCodes 返回上游默认的一批 10 个恢复码。
func GenerateRecoveryCodes() ([]string, error) {
	return GenerateRecoveryCodesN(RecoveryCodeCount)
}

// GenerateRecoveryCodesN 返回 count 个新生成的恢复码。
func GenerateRecoveryCodesN(count int) ([]string, error) {
	if count < 0 {
		return nil, errors.New("security: recovery code count must not be negative")
	}
	codes := make([]string, 0, count)
	for range count {
		raw := make([]byte, RecoveryCodeBytes)
		if _, err := io.ReadFull(rand.Reader, raw); err != nil {
			return nil, err
		}
		codes = append(codes, FormatRecoveryCode(raw))
	}
	return codes, nil
}

// FormatRecoveryCode 把五个原始字节编码为小写、无填充的 base32，
// 并插入用于视觉分隔的 4-4 分隔符。
func FormatRecoveryCode(raw []byte) string {
	b32 := strings.ToLower(recoveryBase32.EncodeToString(raw))
	return b32[:4] + "-" + b32[4:]
}

// NormalizeRecoveryCode 移除视觉分隔符和首尾空白，使手动输入的
// 恢复码无论大小写或空格都得到相同哈希。
func NormalizeRecoveryCode(code string) string {
	return strings.ReplaceAll(
		strings.ReplaceAll(strings.ToLower(strings.TrimSpace(code)), "-", ""),
		" ", "",
	)
}

// HashRecoveryCode 返回存入 recovery_codes.code_hash 的
// 小写 SHA-256 十六进制摘要。
func HashRecoveryCode(code string) string {
	sum := sha256.Sum256([]byte(NormalizeRecoveryCode(code)))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeMatch 以常量时间比较两个字符串，与 Python 的
// hmac.compare_digest 行为一致，用于存储哈希。
func ConstantTimeMatch(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// VerifyRecoveryCode 对用户提交的恢复码做哈希，并以常量时间
// 与存储的恢复码哈希比较。
func VerifyRecoveryCode(code, storedHash string) bool {
	return ConstantTimeMatch(HashRecoveryCode(code), storedHash)
}
