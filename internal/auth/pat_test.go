package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func TestGeneratePAT(t *testing.T) {
	first, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	if !strings.HasPrefix(first.Token, PATPrefix) {
		t.Fatalf("token %q lacks prefix %q", first.Token, PATPrefix)
	}
	if got, want := len(first.Token), len(PATPrefix)+43; got != want {
		t.Fatalf("token length = %d, want %d (32 raw bytes base64url without padding)", got, want)
	}
	encoded := strings.TrimPrefix(first.Token, PATPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("token body is not raw base64url: %v", err)
	}
	if len(raw) != PATRandomBytes {
		t.Fatalf("decoded random bytes = %d, want %d", len(raw), PATRandomBytes)
	}
	if first.Hash != HashToken(first.Token) {
		t.Fatal("Hash does not match HashToken(token)")
	}
	if len(first.Hash) != 64 {
		t.Fatalf("hash length = %d, want 64 hex chars", len(first.Hash))
	}
	if first.Prefix != first.Token[:PATDisplayPrefixLen] || len(first.Prefix) != 14 {
		t.Fatalf("prefix = %q, want first 14 chars %q", first.Prefix, first.Token[:14])
	}
	if !strings.HasPrefix(first.Prefix, PATPrefix) {
		t.Fatalf("display prefix %q lacks PAT prefix", first.Prefix)
	}

	second, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	if first.Token == second.Token || first.Hash == second.Hash {
		t.Fatal("two generated PATs collided")
	}
}

func TestHashTokenKnownVector(t *testing.T) {
	// sha256("abc") 的标准测试向量。
	if got, want := HashToken("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Fatalf("HashToken(abc) = %s, want %s", got, want)
	}
	sum := sha256.Sum256([]byte("bcmcp_example"))
	if got, want := HashToken("bcmcp_example"), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("HashToken = %s, want %s", got, want)
	}
}

func TestVerifyPAT(t *testing.T) {
	generated, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	if !VerifyPAT(generated.Token, generated.Hash) {
		t.Fatal("VerifyPAT rejected the matching token/hash")
	}
	other, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	if VerifyPAT(other.Token, generated.Hash) {
		t.Fatal("VerifyPAT accepted a different token")
	}
	if VerifyPAT(generated.Token, "") {
		t.Fatal("VerifyPAT accepted an empty stored hash")
	}
	if VerifyPAT(generated.Token, "not-a-hash") {
		t.Fatal("VerifyPAT accepted a malformed stored hash")
	}
	if VerifyPAT("", generated.Hash) {
		t.Fatal("VerifyPAT accepted an empty token")
	}
	if VerifyPAT(generated.Token, strings.ToUpper(generated.Hash)) {
		t.Fatal("VerifyPAT should compare stored hex exactly")
	}
}

func TestLooksLikePAT(t *testing.T) {
	cases := []struct {
		token string
		want  bool
	}{
		{PATPrefix + "abc", true},
		{PATPrefix, true},
		{"bcmcp", false},
		{"BCMCP_abc", false},
		{" " + PATPrefix + "abc", false},
		{testAccessVector, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := LooksLikePAT(tc.token); got != tc.want {
			t.Errorf("LooksLikePAT(%q) = %v, want %v", tc.token, got, tc.want)
		}
	}
}
