package pathutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("home directory unavailable: %v", err)
	}
	cases := []struct {
		in   string
		want string
	}{
		{"~", home},
		{"~/", home},
		{"~/x", filepath.Join(home, "x")},
		{`~\x`, filepath.Join(home, "x")},
		{"~/a/b", filepath.Join(home, "a", "b")},
		{"", ""},
		{"relative/path", "relative/path"},
		{"./data", "./data"},
		{filepath.Join(home, "abs"), filepath.Join(home, "abs")},
		{" ~/x", " ~/x"},
		{"~/x ", filepath.Join(home, "x ")},
		{"~other/x", "~other/x"},
		{"a~", "a~"},
	}
	for _, tc := range cases {
		if got := ExpandHome(tc.in); got != tc.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
