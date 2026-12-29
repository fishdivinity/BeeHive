package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func TestUploadSnapshotStreamsExactArtifactAndSnapshotBytes(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "snapshot-bytes@example.com", false, true)
	env.seedLedger("l1", "u1", "ext-snap")
	actor := &store.User{ID: "u1"}
	note := "new<&>"
	payload := pyjson.Object{
		{Key: "zeta", Value: "最后"},
		{Key: "content", Value: `{"b":2,"a":1}`},
		{Key: "metadata", Value: pyjson.Object{
			{Key: "m", Value: 2},
			{Key: "note", Value: "old"},
		}},
	}
	metadata := pyjson.Object{
		{Key: "m", Value: 3},
		{Key: "zh", Value: "中文"},
	}
	uploaded, err := env.svc.UploadSnapshot(ctx, actor, "ext-snap", payload, &note, metadata)
	if err != nil {
		t.Fatalf("UploadSnapshot: %v", err)
	}
	if uploaded.SnapshotID == nil || uploaded.Note == nil || *uploaded.Note != note {
		t.Fatalf("UploadSnapshot response = %+v", uploaded)
	}
	if uploaded.Metadata["zh"] != "中文" {
		t.Fatalf("UploadSnapshot metadata zh = %#v", uploaded.Metadata["zh"])
	}
	if _, hasNote := uploaded.Metadata["note"]; hasNote {
		t.Fatalf("UploadSnapshot response metadata must omit note: %#v", uploaded.Metadata)
	}

	// 文件按排序键输出，数据库按 normalized 的插入序输出；两者都由同一编码器
	// 逐字节生成，不能因流式化或键序不同而改写内容。
	wantArtifact := `{"content": "{\"b\":2,\"a\":1}", "metadata": {"m": 3, "note": "new<&>", "zh": "中文"}, "zeta": "最后"}`
	wantSnapshot := `{"zeta": "最后", "content": "{\"b\":2,\"a\":1}", "metadata": {"m": 3, "note": "new<&>", "zh": "中文"}}`
	sum := sha256.Sum256([]byte(wantArtifact))
	wantChecksum := hex.EncodeToString(sum[:])
	if uploaded.Checksum != wantChecksum || uploaded.Size != int64(len(wantArtifact)) {
		t.Fatalf("UploadSnapshot checksum/size = %s/%d, want %s/%d",
			uploaded.Checksum, uploaded.Size, wantChecksum, len(wantArtifact))
	}

	var storagePath, artifactChecksum, metadataJSON string
	var artifactSize int64
	if err := env.st.DB().QueryRowContext(ctx, `SELECT storage_path, checksum_sha256, size_bytes, metadata_json
		FROM backup_artifacts WHERE id = ?`, uploaded.ID).Scan(&storagePath, &artifactChecksum, &artifactSize, &metadataJSON); err != nil {
		t.Fatalf("read artifact row: %v", err)
	}
	fileBytes, err := os.ReadFile(storagePath)
	if err != nil {
		t.Fatalf("read artifact file: %v", err)
	}
	if !bytes.Equal(fileBytes, []byte(wantArtifact)) {
		t.Fatalf("artifact bytes:\n got %q\nwant %q", fileBytes, wantArtifact)
	}
	if artifactChecksum != wantChecksum || artifactSize != int64(len(wantArtifact)) {
		t.Fatalf("artifact row checksum/size = %s/%d, want %s/%d",
			artifactChecksum, artifactSize, wantChecksum, len(wantArtifact))
	}
	wantMetadata := `{"m": 3, "zh": "\u4e2d\u6587", "note": "new<&>"}`
	if metadataJSON != wantMetadata {
		t.Fatalf("metadata_json = %q, want %q", metadataJSON, wantMetadata)
	}

	var snapshotJSON string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT snapshot_json FROM backup_snapshots WHERE id = ?`, *uploaded.SnapshotID).
		Scan(&snapshotJSON); err != nil {
		t.Fatalf("read snapshot row: %v", err)
	}
	if snapshotJSON != wantSnapshot {
		t.Fatalf("snapshot_json = %q, want %q", snapshotJSON, wantSnapshot)
	}
}

func countBackupFiles(t *testing.T, root string) int {
	t.Helper()
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return 0
	}
	count := 0
	err := filepath.Walk(root, func(_ string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk backup root: %v", err)
	}
	return count
}

func TestUploadSnapshotLimitStreamsAndCleansUp(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "snapshot-limit@example.com", false, true)
	env.seedLedger("l1", "u1", "ext-limit")
	actor := &store.User{ID: "u1"}
	payload := pyjson.Object{{Key: "content", Value: `{"z":1,"a":2}`}}
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true
	artifact, err := pyjson.Marshal(pyjson.Object{
		{Key: "content", Value: `{"z":1,"a":2}`},
		{Key: "metadata", Value: pyjson.Object{}},
	}, opts)
	if err != nil {
		t.Fatalf("marshal reference artifact: %v", err)
	}
	artifactSize := int64(len(artifact))
	env.cfg.BackupMaxUploadBytes = artifactSize - 1

	_, err = env.svc.UploadSnapshot(ctx, actor, "ext-limit", payload, nil, pyjson.Object{})
	apiErr, ok := errors.AsType[*httpx.APIError](err)
	if !ok || apiErr.Status != http.StatusRequestEntityTooLarge || apiErr.Message != "Backup upload too large" {
		t.Fatalf("oversize upload error = %v, want 413 Backup upload too large", err)
	}
	for _, table := range []string{"backup_artifacts", "backup_snapshots"} {
		var count int
		if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("oversize upload created %d rows in %s", count, table)
		}
	}
	if count := countBackupFiles(t, env.cfg.BackupStorageDir); count != 0 {
		t.Fatalf("oversize upload left %d files under backup root", count)
	}

	// 恰好等于上限应放行，并写出与排序编码一致的完整 artifact。
	env.cfg.BackupMaxUploadBytes = artifactSize
	uploaded, err := env.svc.UploadSnapshot(ctx, actor, "ext-limit", payload, nil, pyjson.Object{})
	if err != nil {
		t.Fatalf("at-limit UploadSnapshot: %v", err)
	}
	if uploaded.Size != artifactSize {
		t.Fatalf("at-limit size = %d, want %d", uploaded.Size, artifactSize)
	}
	if count := countBackupFiles(t, env.cfg.BackupStorageDir); count != 1 {
		t.Fatalf("at-limit upload left %d files under backup root, want 1", count)
	}
}

func TestNormalizeSnapshotPayloadValidationMappings(t *testing.T) {
	invalid := []string{`not-json`, `{`, `{"a":}`, `{"a":1,}`, `{"a":1} trailing`, `{"a":1} {"b":2}`}
	for _, content := range invalid {
		_, err := normalizeSnapshotPayload(pyjson.Object{{Key: "content", Value: content}}, pyjson.Object{})
		apiErr, ok := errors.AsType[*httpx.APIError](err)
		if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Message != "Snapshot content is not valid JSON" {
			t.Fatalf("content %q error = %v, want 400 Snapshot content is not valid JSON", content, err)
		}
	}
	nonObjects := []string{`[]`, `[1, 2]`, `null`, `42`, `true`, `"text"`, `NaN`, `Infinity`}
	for _, content := range nonObjects {
		_, err := normalizeSnapshotPayload(pyjson.Object{{Key: "content", Value: content}}, pyjson.Object{})
		apiErr, ok := errors.AsType[*httpx.APIError](err)
		if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Message != "Snapshot content must be a JSON object" {
			t.Fatalf("content %q error = %v, want 400 Snapshot content must be a JSON object", content, err)
		}
	}

	content := `{"x": NaN, "inf": -Infinity, "nested": {"items": [1, 2.5, null]}}`
	normalized, err := normalizeSnapshotPayload(
		pyjson.Object{{Key: "content", Value: content}, {Key: "extra", Value: "x"}},
		pyjson.Object{{Key: "m", Value: 1}},
	)
	if err != nil {
		t.Fatalf("normalize valid content with NaN: %v", err)
	}
	if got, _ := normalized.Get("content"); got != content {
		t.Fatalf("normalized content = %#v, want original %q", got, content)
	}
	if got, _ := normalized.Get("extra"); got != "x" {
		t.Fatalf("normalized extra = %#v, want x", got)
	}
}

func TestWriteBackupSnapshotArtifactCleansUpOnFailure(t *testing.T) {
	dir := t.TempDir()
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true

	badPath := filepath.Join(dir, "bad.json")
	badOpts := opts
	badOpts.AllowNaN = false
	if _, _, err := writeBackupSnapshotArtifact(badPath, pyjson.Object{{Key: "n", Value: math.NaN()}}, badOpts, 1<<20); !errors.Is(err, pyjson.ErrNaN) {
		t.Fatalf("encode failure = %v, want ErrNaN", err)
	}
	if _, err := os.Stat(badPath); !os.IsNotExist(err) {
		t.Fatalf("encode failure left artifact file: %v", err)
	}

	largePath := filepath.Join(dir, "large.json")
	if _, _, err := writeBackupSnapshotArtifact(largePath, pyjson.Object{{Key: "content", Value: strings.Repeat("x", 1024)}}, opts, 64); !errors.Is(err, errBackupArtifactTooLarge) {
		t.Fatalf("oversize failure = %v, want errBackupArtifactTooLarge", err)
	}
	if _, err := os.Stat(largePath); !os.IsNotExist(err) {
		t.Fatalf("oversize failure left artifact file: %v", err)
	}
}
