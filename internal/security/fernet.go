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

// ErrInvalidFernetToken covers malformed base64, bad version, bad MAC,
// malformed ciphertext, and invalid padding. Callers only need one outcome:
// the token must be rejected as a whole.
var ErrInvalidFernetToken = errors.New("security: invalid Fernet token")

// Fernet implements cryptography.fernet.Fernet's 0x80 token format.
type Fernet struct {
	signingKey    [16]byte
	encryptionKey [16]byte
	// Unexported seams keep tests deterministic without weakening production
	// defaults (crypto/rand and the wall clock).
	rand io.Reader
	now  func() time.Time
}

// DeriveFernetKey returns the 32 raw key bytes derived from JWT_SECRET.
// Python wraps these bytes with urlsafe_b64encode to satisfy Fernet's string
// key format; the decoded key material is identical.
func DeriveFernetKey(jwtSecret string) []byte {
	sum := sha256.Sum256([]byte(jwtSecret))
	return sum[:]
}

// NewFernet derives a Fernet cipher from JWT_SECRET, matching upstream
// urlsafe_b64encode(sha256(jwt_secret)) key derivation.
func NewFernet(jwtSecret string) *Fernet {
	key := DeriveFernetKey(jwtSecret)
	f, _ := NewFernetFromKey(key) // SHA-256 always produces 32 bytes.
	return f
}

// NewFernetFromKey constructs a Fernet cipher from a raw 32-byte key.
func NewFernetFromKey(rawKey []byte) (*Fernet, error) {
	if len(rawKey) != 32 {
		return nil, fmt.Errorf("security: Fernet key must be 32 bytes, got %d", len(rawKey))
	}
	f := &Fernet{rand: rand.Reader, now: time.Now}
	// cryptography.fernet splits the key into signing_key = key[:16] and
	// encryption_key = key[16:]; swapping halves makes every Python token fail.
	copy(f.signingKey[:], rawKey[:16])
	copy(f.encryptionKey[:], rawKey[16:])
	return f, nil
}

// Encrypt encrypts plaintext into a padded URL-safe base64 Fernet token.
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

// Decrypt verifies the HMAC before decrypting or removing PKCS#7 padding.
// Upstream uses plain Fernet without a TTL or MultiFernet, so timestamp age is
// intentionally not enforced here.
func (f *Fernet) Decrypt(token string) ([]byte, error) {
	raw, err := base64.URLEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, ErrInvalidFernetToken
	}
	// version(1) + timestamp(8) + IV(16) + at least one ciphertext block + MAC.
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

// EncryptTOTPSecret encrypts a base32 TOTP secret the way upstream's
// encrypt_totp_secret stores it.
func EncryptTOTPSecret(jwtSecret, secret string) (string, error) {
	return NewFernet(jwtSecret).Encrypt([]byte(secret))
}

// DecryptTOTPSecret decrypts a stored TOTP secret.
func DecryptTOTPSecret(jwtSecret, encryptedSecret string) (string, error) {
	plain, err := NewFernet(jwtSecret).Decrypt(encryptedSecret)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
