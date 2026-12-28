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
	// DefaultPBKDF2Rounds matches passlib's pbkdf2_sha256 default (29000),
	// not the larger defaults used by newer password schemes.
	DefaultPBKDF2Rounds       = 29000
	DefaultPBKDF2SaltSize     = 16
	DefaultPBKDF2ChecksumSize = 32

	// These bounds keep a malformed database value from turning login into an
	// unbounded CPU/memory allocation; they are far above passlib's defaults.
	maxPBKDF2Rounds       = 10_000_000
	maxPBKDF2SaltSize     = 1024
	maxPBKDF2ChecksumSize = 128
)

// passlib's "ab64" variant is standard base64 without padding and with '+'
// replaced by '.', not the crypt-style "./0-9A-Za-z" alphabet.
const passlibAB64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789./"

var passlibAB64 = base64.NewEncoding(passlibAB64Alphabet).WithPadding(base64.NoPadding).Strict()

// ErrInvalidPasswordHash reports a password hash that is not valid
// passlib pbkdf2_sha256 syntax.
var ErrInvalidPasswordHash = errors.New("security: invalid pbkdf2_sha256 hash")

// EncodePasslibBase64 encodes data in passlib's ab64 form.
func EncodePasslibBase64(data []byte) string {
	return passlibAB64.EncodeToString(data)
}

// DecodePasslibBase64 decodes passlib's ab64 form. passlib's decoder also
// accepts the standard '+' character, so verification can read exported
// hashes that still use it.
func DecodePasslibBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, "=\r\n") {
		return nil, ErrInvalidPasswordHash
	}
	// "AB64" uses '.' where standard base64 uses '+'. Mapping both spellings
	// to '.' preserves compatibility with passlib's ab64_decode.
	s = strings.ReplaceAll(s, "+", ".")
	data, err := passlibAB64.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: base64: %v", ErrInvalidPasswordHash, err)
	}
	return data, nil
}

// PBKDF2SHA256 computes RFC 8018 PBKDF2-HMAC-SHA256.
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
	// empty || "$pbkdf2-sha256" || rounds || salt || checksum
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

// VerifyPassword checks a password against a passlib pbkdf2_sha256 hash. A
// valid hash with a wrong password returns (false, nil); only malformed hash
// syntax returns an error.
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

// HashPassword hashes password in passlib's default pbkdf2_sha256 format.
func HashPassword(password string) (string, error) {
	salt := make([]byte, DefaultPBKDF2SaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", err
	}
	return hashPasswordWithSalt(password, salt, DefaultPBKDF2Rounds)
}

// HashToken returns the lowercase SHA-256 hex digest used for PAT and invite
// lookup keys.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
