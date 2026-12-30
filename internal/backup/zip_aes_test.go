package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTreeForZip(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{
		"db.sqlite3":            []byte("SQLite format 3\x00 payload"),
		"attachments/u1/a.png":  {0x89, 0x50, 0x4e, 0x47, 0x00, 0xff, 0x10, 0x20},
		"attachments/empty.bin": {},
		"attachments/中文/说明.txt": []byte("中文内容\n"),
	}
	for rel, data := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func TestEncryptedZipRoundTripAndWrongPassword(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	files := writeTreeForZip(t, src)
	out := filepath.Join(root, "out.zip")
	size, err := BuildEncryptedZip(src, out, "p@ss word 中文")
	if err != nil {
		t.Fatalf("build encrypted zip: %v", err)
	}
	if size <= 0 {
		t.Fatalf("size = %d", size)
	}
	if st, _ := os.Stat(out); st.Size() != size {
		t.Fatalf("stat size %d != %d", st.Size(), size)
	}
	dst := filepath.Join(root, "dst")
	if err := ExtractZip(out, dst, "p@ss word 中文"); err != nil {
		t.Fatalf("extract: %v", err)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read extracted %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("extracted %s = %q want %q", rel, got, want)
		}
	}
	if err := ExtractZip(out, filepath.Join(root, "bad"), "wrong"); err == nil {
		t.Fatal("wrong password should fail")
	}
	if err := ExtractZip(out, filepath.Join(root, "empty"), ""); err == nil {
		t.Fatal("empty password should fail on encrypted zip")
	}
}

func TestTargzRoundTripAndHardlink(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	files := writeTreeForZip(t, src)
	linkDst := filepath.Join(root, "linked")
	n, err := HardlinkTree(src, linkDst)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(files) {
		t.Fatalf("hard-linked %d want %d", n, len(files))
	}
	out := filepath.Join(root, "out.tar.gz")
	size, err := BuildTargz(linkDst, out)
	if err != nil || size <= 0 {
		t.Fatalf("build tar.gz: size=%d err=%v", size, err)
	}
	extracted := filepath.Join(root, "extracted")
	if err := ExtractTarGz(out, extracted); err != nil {
		t.Fatalf("extract tar.gz: %v", err)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(extracted, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read extracted %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("extracted %s mismatch", rel)
		}
	}
}

func TestRetentionAndFilenameParsing(t *testing.T) {
	utc := func(y int, m int, d int) time.Time {
		return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	}
	ts, ok := ParseBackupFilename("20260612-040000Z.tar.gz", nil)
	if !ok || !ts.Equal(time.Date(2026, 6, 12, 4, 0, 0, 0, time.UTC)) {
		t.Fatalf("parse Z failed: %v %v", ts, ok)
	}
	ts, ok = ParseBackupFilename("20260612-040000.zip", time.FixedZone("CST", 8*3600))
	if !ok || !ts.Equal(time.Date(2026, 6, 11, 20, 0, 0, 0, time.UTC)) {
		t.Fatalf("parse local failed: %v %v", ts, ok)
	}
	for _, bad := range []string{"not-a-backup.txt", "backup-20260612.tar.gz", "20260612-040000Z.tar"} {
		if _, ok := ParseBackupFilename(bad, nil); ok {
			t.Fatalf("expected invalid: %s", bad)
		}
	}
	items := []map[string]any{
		{"Name": "20260610-040000Z.tar.gz", "IsDir": false},
		{"Name": "20260611-040000Z.tar.gz", "IsDir": false},
		{"Name": "subdir", "IsDir": true},
		{"Name": "README.md", "IsDir": false},
	}
	list := FilterBackupFiles(items, nil)
	if len(list) != 2 {
		t.Fatalf("filtered = %v", list)
	}
	files := []RemoteFile{
		{Name: "20260601-040000Z.tar.gz", Timestamp: utc(2026, 6, 1)},
		{Name: "20260605-040000Z.tar.gz", Timestamp: utc(2026, 6, 5)},
		{Name: "20260612-040000Z.tar.gz", Timestamp: utc(2026, 6, 12)},
	}
	del := ComputeRetentionDeletes(files, 7, utc(2026, 6, 15), 1, nil)
	if len(del) != 2 || del[0].Name != "20260605-040000Z.tar.gz" || del[1].Name != "20260601-040000Z.tar.gz" {
		t.Fatalf("delete = %v", del)
	}
	old := []RemoteFile{
		{Name: "a", Timestamp: utc(2026, 1, 1)},
		{Name: "b", Timestamp: utc(2026, 1, 2)},
		{Name: "c", Timestamp: utc(2026, 1, 3)},
	}
	del = ComputeRetentionDeletes(old, 1, utc(2026, 6, 15), 1, nil)
	if len(del) != 2 {
		t.Fatalf("keep-one delete = %v", del)
	}
	for _, f := range del {
		if f.Name == "c" {
			t.Fatalf("newest deleted: %v", del)
		}
	}
}
