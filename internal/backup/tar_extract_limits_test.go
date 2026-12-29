package backup

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarTestEntry struct {
	name string
	body string
}

func writeTestTarGz(t *testing.T, path string, entries []tarTestEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractTarGzAtomicStagingAndLimits(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "backup.tar.gz")
	writeTestTarGz(t, archive, []tarTestEntry{
		{name: "a.txt", body: strings.Repeat("a", 700)},
		{name: "b.txt", body: strings.Repeat("b", 700)},
	})

	cases := []struct {
		name    string
		limits  tarExtractLimits
		wantErr string
	}{
		{
			name:    "per entry",
			limits:  tarExtractLimits{maxEntries: 10, maxEntry: 512, maxTotal: 2048},
			wantErr: "per-entry",
		},
		{
			name:    "total",
			limits:  tarExtractLimits{maxEntries: 10, maxEntry: 1024, maxTotal: 1024},
			wantErr: "total extracted size",
		},
		{
			name:    "entry count",
			limits:  tarExtractLimits{maxEntries: 1, maxEntry: 1024, maxTotal: 2048},
			wantErr: "entries",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(root, "dst-"+tc.name)
			if err := os.MkdirAll(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			err := extractTarGzWithLimits(archive, dst, tc.limits)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			entries, readErr := os.ReadDir(dst)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("failed extraction left partial files: %v", entries)
			}
			siblings, _ := os.ReadDir(root)
			for _, e := range siblings {
				if strings.HasPrefix(e.Name(), ".extract-tar-") {
					t.Fatalf("failed extraction left staging dir %s", e.Name())
				}
			}
		})
	}

	okDst := filepath.Join(root, "dst-ok")
	if err := ExtractTarGz(archive, okDst); err != nil {
		t.Fatalf("ExtractTarGz: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(okDst, "a.txt")); err != nil || len(data) != 700 {
		t.Fatalf("extracted a.txt len=%d err=%v", len(data), err)
	}
}
