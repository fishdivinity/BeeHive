package security

import (
	"regexp"
	"testing"
	"time"
)

func TestGenerateTOTPSecret(t *testing.T) {
	shape := regexp.MustCompile(`^[A-Z2-7]{32}$`)
	seen := make(map[string]bool)
	for range 32 {
		secret, err := GenerateTOTPSecret()
		if err != nil {
			t.Fatal(err)
		}
		if !shape.MatchString(secret) {
			t.Fatalf("GenerateTOTPSecret = %q, want 32 base32 chars", secret)
		}
		raw, err := decodeTOTPSecret(secret)
		if err != nil || len(raw) != 20 {
			t.Fatalf("decodeTOTPSecret(%q) = (%d bytes, %v), want 20 bytes", secret, len(raw), err)
		}
		seen[secret] = true
	}
	if len(seen) != 32 {
		t.Fatalf("generated %d unique secrets out of 32", len(seen))
	}
}

func TestTOTPCrossLanguageVectors(t *testing.T) {
	// pyotp 2.12.5: pyotp.TOTP(secret).at(timestamp).
	vectors := []struct {
		secret string
		unix   int64
		code   string
	}{
		{"JBSWY3DPEHPK3PXP", 0, "282760"},
		{"JBSWY3DPEHPK3PXP", 59, "996554"},
		{"JBSWY3DPEHPK3PXP", 1111111109, "071271"},
		{"JBSWY3DPEHPK3PXP", 1234567890, "742275"},
		{"JBSWY3DPEHPK3PXP", 1600000000, "368941"},
		// RFC 6238 SHA-1 secret (base32 of "12345678901234567890").
		{"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", 59, "287082"},
		{"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", 1111111109, "081804"},
	}
	for _, tt := range vectors {
		at := time.Unix(tt.unix, 0).UTC()
		got, err := GenerateTOTPCodeAt(tt.secret, at)
		if err != nil {
			t.Fatalf("GenerateTOTPCodeAt(%q, %d): %v", tt.secret, tt.unix, err)
		}
		if got != tt.code {
			t.Errorf("GenerateTOTPCodeAt(%q, %d) = %q, want %q", tt.secret, tt.unix, got, tt.code)
		}
		if !VerifyTOTPCodeAt(tt.secret, got, at) {
			t.Errorf("VerifyTOTPCodeAt(%q, %q, %d) = false", tt.secret, got, tt.unix)
		}
	}
}

func TestVerifyTOTPWindowAndNormalization(t *testing.T) {
	const secret = "JBSWY3DPEHPK3PXP"
	at := time.Unix(1600000000, 0).UTC()
	code, err := GenerateTOTPCodeAt(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		if !VerifyTOTPCodeAt(secret, code, at.Add(offset)) {
			t.Errorf("code rejected at offset %s", offset)
		}
	}
	for _, offset := range []time.Duration{-60 * time.Second, 60 * time.Second} {
		if VerifyTOTPCodeAt(secret, code, at.Add(offset)) {
			t.Errorf("code accepted outside ±1 window at offset %s", offset)
		}
	}
	spaced := " " + code[:2] + " " + code[2:4] + " " + code[4:] + " "
	if !VerifyTOTPCodeAt(secret, spaced, at) {
		t.Errorf("spaced code %q rejected", spaced)
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", code[:5] + "x", "36\t8941", "１２３４５６"} {
		if VerifyTOTPCodeAt(secret, bad, at) {
			t.Errorf("malformed code %q accepted", bad)
		}
	}
	if VerifyTOTPCodeAt(secret, "000000", at) {
		t.Error("wrong code accepted")
	}
	if VerifyTOTPCodeAt("", code, at) || VerifyTOTPCodeAt("!!!", code, at) {
		t.Error("empty or invalid secret accepted")
	}
	if _, err := GenerateTOTPCodeAt("!!!", at); err == nil {
		t.Error("GenerateTOTPCodeAt accepted invalid secret")
	}
	// Lowercase base32 is accepted by pyotp's casefold decoding.
	if got, err := GenerateTOTPCodeAt("jbswy3dpehpk3pxp", at); err != nil || got != code {
		t.Errorf("lowercase secret code = (%q, %v), want %q", got, err, code)
	}
}

func TestBuildOTPAuthURI(t *testing.T) {
	const secret = "JBSWY3DPEHPK3PXP"
	tests := []struct {
		name    string
		account string
		issuer  string
		image   string
		want    string
	}{
		{
			name:    "default issuer",
			account: "foo@example.com",
			issuer:  "",
			want:    "otpauth://totp/BeeCount%3Afoo%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=BeeCount&algorithm=SHA1&digits=6&period=30",
		},
		{
			name:    "custom unicode issuer and account quoting",
			account: "foo+bar@example.com",
			issuer:  "我的 云: bees",
			want:    "otpauth://totp/%E6%88%91%E7%9A%84%20%E4%BA%91%3A%20bees%3Afoo%2Bbar%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=%E6%88%91%E7%9A%84%20%E4%BA%91%3A%20bees&algorithm=SHA1&digits=6&period=30",
		},
		{
			name:    "image url and trim",
			account: "foo@example.com",
			issuer:  "BeeCount",
			image:   "  https://cdn.example.com/a b/logo.png?x=1&y=2  ",
			want:    "otpauth://totp/BeeCount%3Afoo%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=BeeCount&algorithm=SHA1&digits=6&period=30&image=https://cdn.example.com/a%20b/logo.png?x=1&y=2",
		},
		{
			name:    "whitespace image omitted",
			account: "foo@example.com",
			issuer:  "BeeCount",
			image:   "   ",
			want:    "otpauth://totp/BeeCount%3Afoo%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=BeeCount&algorithm=SHA1&digits=6&period=30",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BuildOTPAuthURI(secret, tt.account, tt.issuer, tt.image); got != tt.want {
				t.Fatalf("BuildOTPAuthURI() = %q\nwant %q", got, tt.want)
			}
		})
	}
}
