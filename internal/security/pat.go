package security

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"strings"
)

const (
	// PATPrefix makes BeeCount MCP tokens recognizable to users and secret
	// scanners, matching upstream's "bcmcp_" convention.
	PATPrefix = "bcmcp_"
	// PATRandomBytes gives 256 bits of entropy; base64url without padding
	// yields 43 characters after the prefix.
	PATRandomBytes = 32
	// PATDisplayPrefixLen includes the prefix: bcmcp_ + first 8 random chars.
	PATDisplayPrefixLen = 14
)

// GeneratePAT returns (plaintext, tokenHash, displayPrefix). Only the hash and
// display prefix should be persisted; plaintext is shown once at creation.
func GeneratePAT() (plaintext, tokenHash, displayPrefix string, err error) {
	raw := make([]byte, PATRandomBytes)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", "", "", err
	}
	// Go's RawURLEncoding is equivalent to Python's secrets.token_urlsafe(32)
	// after stripping '=' padding from urlsafe_b64encode.
	plaintext = PATPrefix + base64.RawURLEncoding.EncodeToString(raw)
	tokenHash = HashToken(plaintext)
	displayPrefix = plaintext[:PATDisplayPrefixLen]
	return plaintext, tokenHash, displayPrefix, nil
}

// LooksLikePAT implements the fast prefix-based routing check.
func LooksLikePAT(token string) bool {
	return strings.HasPrefix(token, PATPrefix)
}

// VerifyPATHash hashes the presented token and compares it in constant time
// with the stored SHA-256 hex digest. Database lookup and expiry/revocation
// checks belong to the caller.
func VerifyPATHash(providedToken, storedHash string) bool {
	return ConstantTimeMatch(HashToken(providedToken), storedHash)
}
