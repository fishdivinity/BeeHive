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
	TOTPDigits = 6
	TOTPPeriod = 30
	// TOTPValidWindow is pyotp's valid_window=1: accept one 30-second step
	// before and after the current one.
	TOTPValidWindow = 1
	// DefaultTOTPIssuer is settings.totp_issuer_name's upstream default.
	DefaultTOTPIssuer = "BeeCount"
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret returns a 32-character base32 secret (160 bits), matching
// pyotp.random_base32()'s default alphabet and length.
func GenerateTOTPSecret() (string, error) {
	// 20 random bytes encode to exactly 32 unpadded base32 characters. Drawing
	// directly from crypto/rand avoids pyotp's historical generic random source.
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
	// Python's base64.b32decode(casefold=True) accepts lowercase and missing
	// padding. Re-add padding only for Go's standard decoder.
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

// GenerateTOTPCode generates the current 6-digit TOTP code.
func GenerateTOTPCode(secret string) (string, error) {
	return GenerateTOTPCodeAt(secret, time.Now())
}

// GenerateTOTPCodeAt generates the 6-digit TOTP code at a specific instant.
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

// VerifyTOTPCode verifies a 6-digit code at the current time.
func VerifyTOTPCode(secret, code string) bool {
	return VerifyTOTPCodeAt(secret, code, time.Now())
}

// VerifyTOTPCodeAt verifies a 6-digit code over the current step and its ±1
// neighbours. Every candidate is compared with subtle.ConstantTimeCompare, and
// all three windows are evaluated instead of returning early on a window hit.
func VerifyTOTPCodeAt(secret, code string, at time.Time) bool {
	if secret == "" || code == "" {
		return false
	}
	// Mirror upstream verify_totp_code: strip outer whitespace, remove ASCII
	// spaces, then require exactly six ASCII digits.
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

// pythonQuote mirrors urllib.parse.quote(s, safe=safe): RFC 3986 unreserved
// bytes stay literal, safe adds caller-allowed punctuation, everything else
// (including UTF-8 bytes) becomes uppercase %XX.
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

// BuildOTPAuthURI builds the provisioning URI exactly as upstream's
// build_otpauth_uri does. An empty issuer falls back to BeeCount; an empty or
// whitespace-only imageURL omits the image parameter.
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
