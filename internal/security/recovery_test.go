package security

import (
	"regexp"
	"testing"
)

func TestGenerateRecoveryCodesShape(t *testing.T) {
	shape := regexp.MustCompile(`^[a-z2-7]{4}-[a-z2-7]{4}$`)
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != RecoveryCodeCount {
		t.Fatalf("got %d recovery codes, want %d", len(codes), RecoveryCodeCount)
	}
	seen := make(map[string]bool, len(codes))
	for _, code := range codes {
		if !shape.MatchString(code) {
			t.Errorf("recovery code %q does not match xxxx-xxxx base32 lowercase", code)
		}
		if len(code) != 9 {
			t.Errorf("len(%q) = %d, want 9", code, len(code))
		}
		seen[code] = true
	}
	if len(seen) != len(codes) {
		t.Fatalf("generated duplicate recovery codes: %v", codes)
	}

	custom, err := GenerateRecoveryCodesN(3)
	if err != nil || len(custom) != 3 {
		t.Fatalf("GenerateRecoveryCodesN(3) = (%v, %v)", custom, err)
	}
	empty, err := GenerateRecoveryCodesN(0)
	if err != nil || len(empty) != 0 {
		t.Fatalf("GenerateRecoveryCodesN(0) = (%v, %v)", empty, err)
	}
	if _, err := GenerateRecoveryCodesN(-1); err == nil {
		t.Error("GenerateRecoveryCodesN(-1) succeeded")
	}
}

func TestRecoveryCodeFormattingAndHashes(t *testing.T) {
	// Python 中对应：base64.b32encode(bytes([0,1,2,3,4])).lower() -> aaaqeaye。
	if got := FormatRecoveryCode([]byte{0, 1, 2, 3, 4}); got != "aaaq-eaye" {
		t.Fatalf("FormatRecoveryCode = %q, want aaaq-eaye", got)
	}

	vectors := []struct {
		input string
		norm  string
		hash  string
	}{
		{"aaaq-eaye", "aaaqeaye", "fccde2745c8a8f49758d6118b91cebd4c74d587d607aec860a581c162e71424a"},
		{" AAAA-EAYE ", "aaaaeaye", "4f1c3270822533c5c1ae920323b193716253d531856a7cbecaa8cc63a6825050"},
		{"aaaa eaye", "aaaaeaye", "4f1c3270822533c5c1ae920323b193716253d531856a7cbecaa8cc63a6825050"},
		{"AA-A-AAEA-YE", "aaaaaeaye", "b2af358adb43f0a9b91b2ad78e52f467c508adc5c316f7bf59f46d916efc547f"},
	}
	for _, tt := range vectors {
		if got := NormalizeRecoveryCode(tt.input); got != tt.norm {
			t.Errorf("NormalizeRecoveryCode(%q) = %q, want %q", tt.input, got, tt.norm)
		}
		if got := HashRecoveryCode(tt.input); got != tt.hash {
			t.Errorf("HashRecoveryCode(%q) = %q, want %q", tt.input, got, tt.hash)
		}
	}
	stored := HashRecoveryCode("aaaq-eaye")
	if !VerifyRecoveryCode(" AAAQ-EAYE ", stored) {
		t.Error("VerifyRecoveryCode rejected normalized variant of correct code")
	}
	if VerifyRecoveryCode("aaaa-eaye", stored) {
		t.Error("VerifyRecoveryCode accepted wrong code")
	}
	if !ConstantTimeMatch(stored, stored) || ConstantTimeMatch(stored, stored[:63]) || ConstantTimeMatch("a", "b") {
		t.Error("ConstantTimeMatch returned unexpected result")
	}
}
