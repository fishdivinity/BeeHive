package security

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// DefaultPBKDF2Rounds 匹配 passlib 的 pbkdf2_sha256 默认值（29000），
	// 而不是较新密码方案使用的更大默认值。
	DefaultPBKDF2Rounds = 29000
	// DefaultPBKDF2SaltSize 是 passlib pbkdf2_sha256 的默认盐长度（字节）。
	DefaultPBKDF2SaltSize = 16
	// DefaultPBKDF2ChecksumSize 是 SHA-256 输出长度（字节）。
	DefaultPBKDF2ChecksumSize = 32

	// 这些上限防止异常的数据库值把登录变成无界的 CPU/内存分配；
	// 它们远高于 passlib 的默认值。
	maxPBKDF2Rounds       = 10_000_000
	maxPBKDF2SaltSize     = 1024
	maxPBKDF2ChecksumSize = 128
)

// passlib 的 "ab64" 变体是去掉填充、
// 并把 '+' 替换为 '.' 的标准 base64，而非 crypt 风格的 "./0-9A-Za-z" 字母表。
const passlibAB64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789./"

var passlibAB64 = base64.NewEncoding(passlibAB64Alphabet).WithPadding(base64.NoPadding).Strict()

// ErrInvalidPasswordHash 表示密码哈希不是合法的
// passlib pbkdf2_sha256 语法。
var ErrInvalidPasswordHash = errors.New("security: invalid pbkdf2_sha256 hash")

// EncodePasslibBase64 以 passlib 的 ab64 形式编码数据。
func EncodePasslibBase64(data []byte) string {
	return passlibAB64.EncodeToString(data)
}

// DecodePasslibBase64 解码 passlib 的 ab64 形式。
// passlib 的解码器也接受标准 '+' 字符，因此验证流程可以
// 读取仍使用该字符的导出哈希。
func DecodePasslibBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, "=\r\n") {
		return nil, ErrInvalidPasswordHash
	}
	// "AB64" 在标准 base64 使用 '+' 的位置使用 '.'。同时接受两种拼写
	// 以保持与 passlib 的 ab64_decode 兼容。
	s = strings.ReplaceAll(s, "+", ".")
	data, err := passlibAB64.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: base64: %w", ErrInvalidPasswordHash, err)
	}
	return data, nil
}

// PBKDF2SHA256 计算 RFC 8018 PBKDF2-HMAC-SHA256。
func PBKDF2SHA256(password string, salt []byte, rounds, keyLen int) ([]byte, error) {
	if rounds <= 0 {
		return nil, errors.New("security: pbkdf2 rounds must be positive")
	}
	if keyLen <= 0 {
		return nil, errors.New("security: pbkdf2 key length must be positive")
	}
	return pbkdf2.Key(sha256.New, password, salt, rounds, keyLen)
}

type parsedPasswordHash struct {
	rounds   int
	salt     []byte
	checksum []byte
}

func parsePasswordHash(passwordHash string) (parsedPasswordHash, error) {
	// 空串 || "$pbkdf2-sha256" || rounds || salt || checksum
	parts := strings.Split(passwordHash, "$")
	if len(parts) != 5 || parts[0] != "" || parts[1] != "pbkdf2-sha256" {
		return parsedPasswordHash{}, ErrInvalidPasswordHash
	}
	if parts[2] == "" {
		return parsedPasswordHash{}, ErrInvalidPasswordHash
	}
	for i := 0; i < len(parts[2]); i++ {
		if parts[2][i] < '0' || parts[2][i] > '9' {
			return parsedPasswordHash{}, ErrInvalidPasswordHash
		}
	}
	rounds, err := strconv.Atoi(parts[2])
	if err != nil || rounds <= 0 || rounds > maxPBKDF2Rounds {
		return parsedPasswordHash{}, ErrInvalidPasswordHash
	}
	salt, err := DecodePasslibBase64(parts[3])
	if err != nil || len(salt) == 0 || len(salt) > maxPBKDF2SaltSize {
		return parsedPasswordHash{}, ErrInvalidPasswordHash
	}
	checksum, err := DecodePasslibBase64(parts[4])
	if err != nil || len(checksum) == 0 || len(checksum) > maxPBKDF2ChecksumSize {
		return parsedPasswordHash{}, ErrInvalidPasswordHash
	}
	return parsedPasswordHash{rounds: rounds, salt: salt, checksum: checksum}, nil
}

// VerifyPassword 用 passlib pbkdf2_sha256 哈希校验密码。
// 合法哈希配错误密码返回 (false, nil)；只有哈希语法错误
// 才返回 error。
func VerifyPassword(password, passwordHash string) (bool, error) {
	parsed, err := parsePasswordHash(passwordHash)
	if err != nil {
		return false, err
	}
	derived, err := PBKDF2SHA256(password, parsed.salt, parsed.rounds, len(parsed.checksum))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(derived, parsed.checksum) == 1, nil
}

func hashPasswordWithSalt(password string, salt []byte, rounds int) (string, error) {
	if rounds <= 0 {
		return "", errors.New("security: pbkdf2 rounds must be positive")
	}
	if len(salt) == 0 {
		return "", errors.New("security: pbkdf2 salt must not be empty")
	}
	derived, err := PBKDF2SHA256(password, salt, rounds, DefaultPBKDF2ChecksumSize)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$pbkdf2-sha256$%d$%s$%s",
		rounds, EncodePasslibBase64(salt), EncodePasslibBase64(derived)), nil
}

// HashPassword 以 passlib 默认的 pbkdf2_sha256 格式计算密码哈希。
func HashPassword(password string) (string, error) {
	salt := make([]byte, DefaultPBKDF2SaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", err
	}
	return hashPasswordWithSalt(password, salt, DefaultPBKDF2Rounds)
}

// HashToken 返回 PAT 与邀请码查找键使用的
// 小写 SHA-256 十六进制摘要。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
