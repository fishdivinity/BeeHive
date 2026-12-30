package security

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

func TestGeneratePATShapeAndVerification(t *testing.T) {
	urlSafe := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	hexHash := regexp.MustCompile(`^[0-9a-f]{64}$`)
	seen := make(map[string]bool)
	for range 32 {
		plaintext, tokenHash, prefix, err := GeneratePAT()
		if err != nil {
			t.Fatal(err)
		}
		if !LooksLikePAT(plaintext) || !strings.HasPrefix(plaintext, "bcmcp_") {
			t.Fatalf("plaintext %q lacks PAT prefix", plaintext)
		}
		suffix := strings.TrimPrefix(plaintext, PATPrefix)
		if !urlSafe.MatchString(suffix) {
			t.Fatalf("suffix %q is not 43 chars of unpadded url-safe base64", suffix)
		}
		raw, err := base64.RawURLEncoding.DecodeString(suffix)
		if err != nil || len(raw) != PATRandomBytes {
			t.Fatalf("suffix decodes to (%d bytes, %v), want %d", len(raw), err, PATRandomBytes)
		}
		if len(plaintext) != len(PATPrefix)+43 {
			t.Fatalf("len(plaintext) = %d, want %d", len(plaintext), len(PATPrefix)+43)
		}
		if !hexHash.MatchString(tokenHash) || tokenHash != HashToken(plaintext) {
			t.Fatalf("tokenHash %q is not sha256 hex of plaintext", tokenHash)
		}
		if len(prefix) != PATDisplayPrefixLen || prefix != plaintext[:PATDisplayPrefixLen] || !strings.HasPrefix(prefix, PATPrefix) {
			t.Fatalf("display prefix %q is not plaintext[:%d]", prefix, PATDisplayPrefixLen)
		}
		if !VerifyPATHash(plaintext, tokenHash) {
			t.Fatal("VerifyPATHash rejected correct token")
		}
		if VerifyPATHash(plaintext+"x", tokenHash) || VerifyPATHash(plaintext, HashToken(plaintext+"x")) {
			t.Fatal("VerifyPATHash accepted wrong token")
		}
		if seen[plaintext] {
			t.Fatal("GeneratePAT produced duplicate token")
		}
		seen[plaintext] = true
	}
}

func TestPATHashAndPrefixVectors(t *testing.T) {
	// Python 中对应："bcmcp_" + urlsafe_b64encode(bytes(range(32))).rstrip("=")。
	token := "bcmcp_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	const wantHash = "6dc70fca2842a9317fb81f2eb24912bcedd6e7b8aacfecf99f6f357594b7e11e"
	if got := HashToken(token); got != wantHash {
		t.Fatalf("HashToken(%q) = %q, want %q", token, got, wantHash)
	}
	if !VerifyPATHash(token, wantHash) {
		t.Fatal("VerifyPATHash rejected known vector")
	}
	if VerifyPATHash(token, strings.ToUpper(wantHash)) {
		t.Fatal("VerifyPATHash accepted uppercase hash")
	}
	if !LooksLikePAT(token) || LooksLikePAT("bcmcpx") || LooksLikePAT("eyJhbGciOiJIUzI1NiJ9") {
		t.Fatal("LooksLikePAT routing check mismatch")
	}
}
