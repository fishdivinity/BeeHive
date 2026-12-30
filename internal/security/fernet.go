package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	fernetVersion    = 0x80
	fernetHeaderSize = 1 + 8 + 16
	fernetMACSize    = sha256.Size
)

// ErrInvalidFernetToken 覆盖 base64 格式错误、版本错误、MAC 错误、
// 密文格式错误与填充无效。调用方只需一种结果：
// 整体拒绝该令牌。
var ErrInvalidFernetToken = errors.New("security: invalid Fernet token")

// Fernet 实现 cryptography.fernet.Fernet 的 0x80 令牌格式。
type Fernet struct {
	signingKey    [16]byte
	encryptionKey [16]byte
	// 非导出的可替换点使测试结果确定，同时不削弱生产默认值
	// （crypto/rand 与系统时钟）。
	rand io.Reader
	now  func() time.Time
}

// DeriveFernetKey 返回从 JWT_SECRET 派生出的 32 字节原始密钥。
// Python 用 urlsafe_b64encode 包装这些字节以满足 Fernet 的字符串
// 密钥格式；解码后的密钥材料完全相同。
func DeriveFernetKey(jwtSecret string) []byte {
	sum := sha256.Sum256([]byte(jwtSecret))
	return sum[:]
}

// NewFernet 从 JWT_SECRET 派生 Fernet 密码器，与上游
// urlsafe_b64encode(sha256(jwt_secret)) 的密钥派生一致。
func NewFernet(jwtSecret string) *Fernet {
	key := DeriveFernetKey(jwtSecret)
	f, _ := NewFernetFromKey(key) // SHA-256 总是产生 32 字节。
	return f
}

// NewFernetFromKey 用 32 字节原始密钥构造 Fernet 密码器。
func NewFernetFromKey(rawKey []byte) (*Fernet, error) {
	if len(rawKey) != 32 {
		return nil, fmt.Errorf("security: Fernet key must be 32 bytes, got %d", len(rawKey))
	}
	f := &Fernet{rand: rand.Reader, now: time.Now}
	// cryptography.fernet 把密钥拆成 signing_key = key[:16] 与
	// encryption_key = key[16:]；两半对调会让所有 Python 令牌校验失败。
	copy(f.signingKey[:], rawKey[:16])
	copy(f.encryptionKey[:], rawKey[16:])
	return f, nil
}

// Encrypt 把明文加密为带填充的 URL-safe base64 Fernet 令牌。
func (f *Fernet) Encrypt(plaintext []byte) (string, error) {
	unix := f.now().Unix()
	if unix < 0 {
		return "", errors.New("security: Fernet timestamp must not be before Unix epoch")
	}
	var iv [aes.BlockSize]byte
	if _, err := io.ReadFull(f.rand, iv[:]); err != nil {
		return "", fmt.Errorf("security: read Fernet IV: %w", err)
	}
	block, err := aes.NewCipher(f.encryptionKey[:])
	if err != nil {
		return "", err
	}
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := make([]byte, len(plaintext)+padding)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padding)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(ciphertext, padded)

	basic := make([]byte, fernetHeaderSize+len(ciphertext))
	basic[0] = fernetVersion
	binary.BigEndian.PutUint64(basic[1:9], uint64(unix))
	copy(basic[9:25], iv[:])
	copy(basic[25:], ciphertext)

	mac := hmac.New(sha256.New, f.signingKey[:])
	mac.Write(basic)
	token := append(basic, mac.Sum(nil)...)
	return base64.URLEncoding.EncodeToString(token), nil
}

// Decrypt 先校验 HMAC，再解密并移除 PKCS#7 填充。
// 上游使用无 TTL、无 MultiFernet 的普通 Fernet，因此这里故意
// 不强制时间戳时效。
func (f *Fernet) Decrypt(token string) ([]byte, error) {
	raw, err := base64.URLEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, ErrInvalidFernetToken
	}
	// version(1) + timestamp(8) + IV(16) + 至少一个密文块 + MAC。
	if len(raw) < fernetHeaderSize+aes.BlockSize+fernetMACSize {
		return nil, ErrInvalidFernetToken
	}
	if raw[0] != fernetVersion {
		return nil, ErrInvalidFernetToken
	}
	authenticated := raw[:len(raw)-fernetMACSize]
	tag := raw[len(raw)-fernetMACSize:]
	mac := hmac.New(sha256.New, f.signingKey[:])
	mac.Write(authenticated)
	if !hmac.Equal(mac.Sum(nil), tag) {
		return nil, ErrInvalidFernetToken
	}

	iv := raw[9:25]
	ciphertext := raw[fernetHeaderSize : len(raw)-fernetMACSize]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, ErrInvalidFernetToken
	}
	block, err := aes.NewCipher(f.encryptionKey[:])
	if err != nil {
		return nil, err
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, ciphertext)

	padding := int(plaintext[len(plaintext)-1])
	if padding == 0 || padding > aes.BlockSize || padding > len(plaintext) {
		return nil, ErrInvalidFernetToken
	}
	for _, b := range plaintext[len(plaintext)-padding:] {
		if int(b) != padding {
			return nil, ErrInvalidFernetToken
		}
	}
	return plaintext[:len(plaintext)-padding], nil
}

// EncryptTOTPSecret 按上游 encrypt_totp_secret 的方式
// 加密 base32 TOTP 密钥后存储。
func EncryptTOTPSecret(jwtSecret, secret string) (string, error) {
	return NewFernet(jwtSecret).Encrypt([]byte(secret))
}

// DecryptTOTPSecret 解密已存储的 TOTP 密钥。
func DecryptTOTPSecret(jwtSecret, encryptedSecret string) (string, error) {
	plain, err := NewFernet(jwtSecret).Decrypt(encryptedSecret)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
