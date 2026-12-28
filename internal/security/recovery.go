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
	RecoveryCodeCount = 10
	// Five random bytes encoded as base32 produce eight characters, split
	// into the human-readable xxxx-xxxx form used by upstream.
	RecoveryCodeBytes = 5
)

var recoveryBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateRecoveryCodes returns the upstream default batch of 10 codes.
func GenerateRecoveryCodes() ([]string, error) {
	return GenerateRecoveryCodesN(RecoveryCodeCount)
}

// GenerateRecoveryCodesN returns count fresh recovery codes.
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

// FormatRecoveryCode encodes five raw bytes as lowercase, unpadded base32 and
// inserts the visual 4-4 separator.
func FormatRecoveryCode(raw []byte) string {
	b32 := strings.ToLower(recoveryBase32.EncodeToString(raw))
	return b32[:4] + "-" + b32[4:]
}

// NormalizeRecoveryCode removes the visual separators and outer whitespace so
// a manually typed code hashes the same regardless of case or spacing.
func NormalizeRecoveryCode(code string) string {
	return strings.ReplaceAll(
		strings.ReplaceAll(strings.ToLower(strings.TrimSpace(code)), "-", ""),
		" ", "",
	)
}

// HashRecoveryCode returns the lowercase SHA-256 hex digest stored in
// recovery_codes.code_hash.
func HashRecoveryCode(code string) string {
	sum := sha256.Sum256([]byte(NormalizeRecoveryCode(code)))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeMatch compares two strings in constant time, matching
// Python's hmac.compare_digest for stored hashes.
func ConstantTimeMatch(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// VerifyRecoveryCode hashes a user-supplied code and compares it with a stored
// recovery-code hash in constant time.
func VerifyRecoveryCode(code, storedHash string) bool {
	return ConstantTimeMatch(HashRecoveryCode(code), storedHash)
}
