package security

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestPasslibBase64(t *testing.T) {
	tests := []struct {
		data []byte
		want string
	}{
		{[]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, "AAECAwQFBgcICQoLDA0ODw"},
		{[]byte{0xfb, 0xff, 0xfe}, ".//."},
	}
	for _, tt := range tests {
		if got := EncodePasslibBase64(tt.data); got != tt.want {
			t.Fatalf("EncodePasslibBase64(%x) = %q, want %q", tt.data, got, tt.want)
		}
	}

	for _, input := range []string{"AAECAwQFBgcICQoLDA0ODw", ".//.", "+//+"} {
		got, err := DecodePasslibBase64(input)
		if err != nil {
			t.Fatalf("DecodePasslibBase64(%q): %v", input, err)
		}
		want := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
		if input == ".//." || input == "+//+" {
			want = []byte{0xfb, 0xff, 0xfe}
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("DecodePasslibBase64(%q) = %x, want %x", input, got, want)
		}
	}

	for _, bad := range []string{"A", "!!!!", "AA==", "AAEC\n"} {
		if _, err := DecodePasslibBase64(bad); err == nil {
			t.Fatalf("DecodePasslibBase64(%q) succeeded, want error", bad)
		}
	}
}

func TestVerifyPasswordPasslibVectors(t *testing.T) {
	// Generated with Python 3.13 + passlib 1.7.4:
	// pbkdf2_sha256.using(rounds=..., salt=...).hash(password)
	vectors := []struct {
		name     string
		password string
		hash     string
	}{
		{
			name:     "default rounds and salt bytes",
			password: "p@ssw0rd",
			hash:     "$pbkdf2-sha256$29000$AAECAwQFBgcICQoLDA0ODw$uQpmFal2EbroKwz7RA3p0cnJY188Al5dZiWM/Ng8VfU",
		},
		{
			name:     "dot alt char",
			password: "hunter2",
			hash:     "$pbkdf2-sha256$29000$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		},
		{
			name:     "non-default rounds",
			password: "hunter2",
			hash:     "$pbkdf2-sha256$60000$MDEyMzQ1Njc4OWFiY2RlZg$HCje9S1HhhL.S98aP.qzeIF0mVujnuXBq8VerKr/LVM",
		},
		{
			name:     "passlib 1.9.6 vector with slash",
			password: "correct horse battery staple",
			hash:     "$pbkdf2-sha256$29000$7F1rDSFkbM25F2JsLQUAQA$MVco/XTRffs4kLWhZ0ZSJaQiR8ouq/1F5draLoFiOJ0",
		},
	}
	for _, tt := range vectors {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := VerifyPassword(tt.password, tt.hash)
			if err != nil || !ok {
				t.Fatalf("VerifyPassword(correct) = (%v, %v), want (true, nil)", ok, err)
			}
			ok, err = VerifyPassword(tt.password+"x", tt.hash)
			if err != nil || ok {
				t.Fatalf("VerifyPassword(wrong) = (%v, %v), want (false, nil)", ok, err)
			}
		})
	}

	salt := bytes.Repeat([]byte{0}, 16)
	for i := range salt {
		salt[i] = byte(i)
	}
	got, err := hashPasswordWithSalt("p@ssw0rd", salt, 29000)
	if err != nil {
		t.Fatal(err)
	}
	if got != vectors[0].hash {
		t.Fatalf("hashPasswordWithSalt() = %q, want Python passlib vector %q", got, vectors[0].hash)
	}
}

func TestVerifyPasswordMalformed(t *testing.T) {
	bad := []string{
		"",
		"not-a-hash",
		"$pbkdf2-sha256$29000$MDEyMzQ1Njc4OWFiY2RlZg",
		"$pbkdf2-sha256$29000$MDEyMzQ1Njc4OWFiY2RlZg$",
		"$pbkdf2-sha256$29000$$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$abc$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$0$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$-1$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$+29000$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$999999999999999999999$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$10000001$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha256$29000$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI$extra",
		"$pbkdf2-sha256$29000$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI=",
		"$pbkdf2-sha256$29000$!!!!$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
		"$pbkdf2-sha512$29000$MDEyMzQ1Njc4OWFiY2RlZg$6Tp0Djya90V0X.NbcvWhBCsR67Opl0MXSGjVTFf1dFI",
	}
	for _, hash := range bad {
		ok, err := VerifyPassword("hunter2", hash)
		if ok || !errors.Is(err, ErrInvalidPasswordHash) {
			t.Errorf("VerifyPassword(%q) = (%v, %v), want (false, ErrInvalidPasswordHash)", hash, ok, err)
		}
	}
}

func TestHashPassword(t *testing.T) {
	for _, password := range []string{"hunter2", "", "密码🔐"} {
		hash, err := HashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(hash, "$pbkdf2-sha256$29000$") {
			t.Fatalf("HashPassword format = %q", hash)
		}
		parsed, err := parsePasswordHash(hash)
		if err != nil {
			t.Fatalf("parsePasswordHash(%q): %v", hash, err)
		}
		if parsed.rounds != DefaultPBKDF2Rounds ||
			len(parsed.salt) != DefaultPBKDF2SaltSize ||
			len(parsed.checksum) != DefaultPBKDF2ChecksumSize {
			t.Fatalf("parsed defaults = rounds:%d salt:%d checksum:%d",
				parsed.rounds, len(parsed.salt), len(parsed.checksum))
		}
		ok, err := VerifyPassword(password, hash)
		if err != nil || !ok {
			t.Fatalf("VerifyPassword(%q) = (%v, %v), want (true, nil)", password, ok, err)
		}
		ok, err = VerifyPassword(password+"wrong", hash)
		if err != nil || ok {
			t.Fatalf("VerifyPassword(wrong password) = (%v, %v), want (false, nil)", ok, err)
		}
	}

	h1, err := HashPassword("same")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := HashPassword("same")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Fatal("two HashPassword calls produced identical salted hashes")
	}
}

func TestPBKDF2SHA256Vectors(t *testing.T) {
	// Python 3.13 hashlib.pbkdf2_hmac('sha256', b'password', b'salt', rounds, 32).
	tests := []struct {
		rounds int
		want   string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, tt := range tests {
		got, err := PBKDF2SHA256("password", []byte("salt"), tt.rounds, 32)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(got) != tt.want {
			t.Errorf("PBKDF2SHA256(rounds=%d) = %x, want %s", tt.rounds, got, tt.want)
		}
	}
	if _, err := PBKDF2SHA256("p", []byte("s"), 0, 32); err == nil {
		t.Error("rounds=0 succeeded")
	}
	if _, err := PBKDF2SHA256("p", []byte("s"), 1, 0); err == nil {
		t.Error("keyLen=0 succeeded")
	}
}
