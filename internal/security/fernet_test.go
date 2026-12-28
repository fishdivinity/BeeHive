package security

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

const testJWTSecret = "test-jwt-secret-at-least-32-bytes-long"

func TestDeriveFernetKey(t *testing.T) {
	key := DeriveFernetKey(testJWTSecret)
	if len(key) != 32 {
		t.Fatalf("len(DeriveFernetKey) = %d, want 32", len(key))
	}
	sum := sha256.Sum256([]byte(testJWTSecret))
	if !bytes.Equal(key, sum[:]) {
		t.Fatalf("DeriveFernetKey = %x, want sha256(JWT_SECRET) = %x", key, sum)
	}
	// Python: base64.urlsafe_b64encode(hashlib.sha256(JWT_SECRET).digest()).
	const pythonKey = "c_Hjvgy3kjS64ISqkuOLB6n6pakBfc_CoUeKxqS5dDQ="
	if got := base64.URLEncoding.EncodeToString(key); got != pythonKey {
		t.Fatalf("encoded derived key = %q, want %q", got, pythonKey)
	}
}

func TestFernetCrossLanguageVectors(t *testing.T) {
	// Encrypted by Python 3.13 cryptography 46.0.2 Fernet(derived_key).
	const pythonToken = "gAAAAABrJ0MR9Lp-uMBqxb4aqQrJXPTlXtjqj9MTepQKhldTYpXeC0z2QJRAoE6GexM8Uxc_H-tlbArURjtuugZyQ2UgpBsH7yWMur4mBF5gzI4-trWGZlY="
	const plaintext = "JBSWY3DPEHPK3PXP"

	f := NewFernet(testJWTSecret)
	got, err := f.Decrypt(pythonToken)
	if err != nil {
		t.Fatalf("Decrypt(Python token): %v", err)
	}
	if string(got) != plaintext {
		t.Fatalf("Decrypt(Python token) = %q, want %q", got, plaintext)
	}

	// Fixed IV+timestamp vector from cryptography's _encrypt_from_parts.
	const fixedPythonToken = "gAAAAABlU_EAAAECAwQFBgcICQoLDA0OD9ZhiSZlMVNGJdt9TNmwB8QtPEaAW1DGmx0NZ973jePAXtWoqMMa8GKOq_sFyNzLeS2vw9cFepJcMhcA9bh98OI="
	iv := make([]byte, 16)
	for i := range iv {
		iv[i] = byte(i)
	}
	f.now = func() time.Time { return time.Unix(1700000000, 0) }
	f.rand = bytes.NewReader(iv)
	token, err := f.Encrypt([]byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	if token != fixedPythonToken {
		t.Fatalf("Encrypt fixed vector = %q, want Python %q", token, fixedPythonToken)
	}
	dec, err := NewFernet(testJWTSecret).Decrypt(fixedPythonToken)
	if err != nil || string(dec) != plaintext {
		t.Fatalf("Decrypt(fixed Python token) = (%q, %v)", dec, err)
	}
}

func TestFernetRoundTripAndPadding(t *testing.T) {
	f := NewFernet(testJWTSecret)
	payloads := [][]byte{
		{},
		[]byte("a"),
		bytes.Repeat([]byte("x"), 15),
		bytes.Repeat([]byte("x"), 16),
		bytes.Repeat([]byte("x"), 17),
		[]byte("密码🔐 with utf8"),
	}
	for _, plaintext := range payloads {
		token, err := f.Encrypt(plaintext)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.URLEncoding.DecodeString(token)
		if err != nil {
			t.Fatalf("token is not padded urlsafe base64: %v", err)
		}
		if raw[0] != 0x80 {
			t.Fatalf("token version = %#x, want 0x80", raw[0])
		}
		if len(raw) != fernetHeaderSize+((len(plaintext)/aes.BlockSize)+1)*aes.BlockSize+fernetMACSize {
			t.Fatalf("unexpected token length %d for plaintext length %d", len(raw), len(plaintext))
		}
		got, err := f.Decrypt(token)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, plaintext) {
			t.Fatalf("round trip = %q, want %q", got, plaintext)
		}
	}
}

func TestFernetRejectsTamperingAndWrongKey(t *testing.T) {
	f := NewFernet(testJWTSecret)
	token, err := f.Encrypt([]byte("JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	positions := []int{0, 5, 10, fernetHeaderSize, len(raw) - fernetMACSize, len(raw) - 1}
	for _, pos := range positions {
		tampered := append([]byte(nil), raw...)
		tampered[pos] ^= 0x01
		badToken := base64.URLEncoding.EncodeToString(tampered)
		if got, err := f.Decrypt(badToken); !errors.Is(err, ErrInvalidFernetToken) {
			t.Errorf("tamper at byte %d: Decrypt = (%q, %v), want ErrInvalidFernetToken", pos, got, err)
		}
	}

	if _, err := NewFernet("another-jwt-secret-at-least-32-bytes").Decrypt(token); !errors.Is(err, ErrInvalidFernetToken) {
		t.Fatalf("Decrypt with wrong key error = %v, want ErrInvalidFernetToken", err)
	}

	for _, bad := range []string{
		"",
		"not-base64!",
		strings.TrimRight(token, "="),
		token[:len(token)/2],
		base64.URLEncoding.EncodeToString([]byte{0x80}),
	} {
		if _, err := f.Decrypt(bad); !errors.Is(err, ErrInvalidFernetToken) {
			t.Errorf("Decrypt(%q) error = %v, want ErrInvalidFernetToken", bad, err)
		}
	}

	if _, err := NewFernetFromKey(make([]byte, 31)); err == nil {
		t.Error("NewFernetFromKey accepted a 31-byte key")
	}
}

func TestFernetRejectsInvalidPaddingAfterValidMAC(t *testing.T) {
	f := NewFernet(testJWTSecret)
	block, err := aes.NewCipher(f.encryptionKey[:])
	if err != nil {
		t.Fatal(err)
	}
	iv := make([]byte, aes.BlockSize)
	badPadded := make([]byte, aes.BlockSize) // Last byte 0 is invalid PKCS#7 padding.
	ciphertext := make([]byte, aes.BlockSize)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, badPadded)

	basic := make([]byte, fernetHeaderSize+len(ciphertext))
	basic[0] = fernetVersion
	binary.BigEndian.PutUint64(basic[1:9], uint64(time.Now().Unix()))
	copy(basic[9:25], iv)
	copy(basic[25:], ciphertext)
	mac := hmac.New(sha256.New, f.signingKey[:])
	mac.Write(basic)
	token := base64.URLEncoding.EncodeToString(append(basic, mac.Sum(nil)...))

	if _, err := f.Decrypt(token); !errors.Is(err, ErrInvalidFernetToken) {
		t.Fatalf("Decrypt(token with invalid padding) error = %v, want ErrInvalidFernetToken", err)
	}
}

func TestFernetNoTTLAndHelpers(t *testing.T) {
	f := NewFernet(testJWTSecret)
	f.now = func() time.Time { return time.Unix(946684800, 0) } // 2000-01-01
	token, err := f.Encrypt([]byte("JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatal(err)
	}
	f.now = func() time.Time { return time.Unix(2051222400, 0) } // 2035-01-01
	if _, err := f.Decrypt(token); err != nil {
		t.Fatalf("old token rejected despite upstream using Fernet without TTL: %v", err)
	}

	encrypted, err := EncryptTOTPSecret(testJWTSecret, "JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatal(err)
	}
	if encrypted == "JBSWY3DPEHPK3PXP" {
		t.Fatal("EncryptTOTPSecret returned plaintext")
	}
	decrypted, err := DecryptTOTPSecret(testJWTSecret, encrypted)
	if err != nil || decrypted != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("DecryptTOTPSecret = (%q, %v)", decrypted, err)
	}
	if _, err := DecryptTOTPSecret("wrong-secret", encrypted); !errors.Is(err, ErrInvalidFernetToken) {
		t.Fatalf("DecryptTOTPSecret wrong key error = %v, want ErrInvalidFernetToken", err)
	}
}
