package auth

import (
	"errors"
	"testing"
)

func TestParseBearer(t *testing.T) {
	valid := []struct {
		header string
		want   string
	}{
		{"Bearer abc.def.ghi", "abc.def.ghi"},
		{"bearer abc", "abc"},
		{"BEARER abc", "abc"},
		{"  Bearer   abc  ", "abc"},
		{"Bearer bcmcp_xyz", "bcmcp_xyz"},
	}
	for _, tc := range valid {
		got, err := ParseBearer(tc.header)
		if err != nil {
			t.Errorf("ParseBearer(%q) error: %v", tc.header, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseBearer(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}

	missing := []string{"", "   ", "\t"}
	for _, header := range missing {
		if _, err := ParseBearer(header); !errors.Is(err, ErrMissingBearer) {
			t.Errorf("ParseBearer(%q) err = %v, want ErrMissingBearer", header, err)
		}
	}

	invalid := []string{
		"Basic abc",
		"Token abc",
		"Bearer",
		"Bearer ",
		"Bearer    ",
		"Bearer a b",
		"Bearer a\tb",
		"Bearer a\r\nb",
		"Bearer\tabc",
		"abc",
	}
	for _, header := range invalid {
		if _, err := ParseBearer(header); !errors.Is(err, ErrInvalidBearer) {
			t.Errorf("ParseBearer(%q) err = %v, want ErrInvalidBearer", header, err)
		}
	}
}

func TestClassifyToken(t *testing.T) {
	cases := []struct {
		token string
		want  TokenKind
	}{
		{PATPrefix + "abc", TokenKindPAT},
		{PATPrefix, TokenKindPAT},
		{testAccessVector, TokenKindJWT},
		{"not.a.jwt", TokenKindJWT},
		{"", TokenKindJWT},
		{"BCMCP_abc", TokenKindJWT},
		{" bcmcp_abc", TokenKindJWT},
	}
	for _, tc := range cases {
		if got := ClassifyToken(tc.token); got != tc.want {
			t.Errorf("ClassifyToken(%q) = %q, want %q", tc.token, got, tc.want)
		}
	}
}
