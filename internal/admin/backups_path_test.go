package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func backupStoragePath(t *testing.T, env *adminEnv, artifactID string) string {
	t.Helper()
	var stored string
	if err := env.st.DB().QueryRowContext(context.Background(),
		`SELECT storage_path FROM backup_artifacts WHERE id = ?`, artifactID).Scan(&stored); err != nil {
		t.Fatalf("read storage_path for %s: %v", artifactID, err)
	}
	return stored
}

func assertBackupDirNames(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	got := make(map[string]bool, len(entries))
	for _, entry := range entries {
		got[entry.Name()] = true
	}
	if len(got) != len(want) {
		t.Fatalf("entries under %s = %v, want %v", dir, got, want)
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("missing %q under %s, got %v", name, dir, got)
		}
	}
}

func assertPathWithinRoot(t *testing.T, root, target string) {
	t.Helper()
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("path %s is outside backup root %s (rel=%q err=%v)", target, root, rel, err)
	}
}

func TestBackupUploadDirRejectsUnsafeSegments(t *testing.T) {
	root := t.TempDir()
	for _, internalID := range []string{"", ".", "..", "../escape", `..\escape`, "a/b", `a\b`, "/abs", `C:\abs`, "x\x00y"} {
		if _, err := backupUploadDir(root, internalID, "db"); err == nil {
			t.Fatalf("backupUploadDir accepted unsafe ledger id %q", internalID)
		}
	}
	got, err := backupUploadDir(root, "ldg_ok-1.2", "snapshot")
	if err != nil {
		t.Fatalf("backupUploadDir valid id: %v", err)
	}
	if want := filepath.Join(root, "ldg_ok-1.2", "snapshot"); got != want {
		t.Fatalf("backupUploadDir = %q, want %q", got, want)
	}
	// 相对配置下仍保留相对落库路径，根内校验以绝对化后的根为准。
	relRoot := filepath.Join("data", "backups")
	got, err = backupUploadDir(relRoot, "ldg_rel", "db")
	if err != nil {
		t.Fatalf("backupUploadDir relative root: %v", err)
	}
	if want := filepath.Join(relRoot, "ldg_rel", "db"); got != want {
		t.Fatalf("backupUploadDir relative root = %q, want %q", got, want)
	}
}

func TestBackupUploadsConfineMaliciousExternalIDs(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	area := t.TempDir()
	storageRoot := filepath.Join(area, "nested", "backups")
	env.cfg.BackupStorageDir = storageRoot

	token := "bh-escape-" + filepath.Base(t.TempDir())
	maliciousExternalIDs := []string{
		"../" + token + "-up1",
		"../../" + token + "-up2",
		`..\` + token + "-win1",
		`..\..\` + token + "-win2",
		"/" + token + "-abs",
		`C:\` + token + "-abs-win",
		token + "/../../" + token + "-mix",
		token + "/nested",
		"..",
		".",
	}

	internalIDs := make([]string, 0, len(maliciousExternalIDs))
	for i, externalID := range maliciousExternalIDs {
		internalID := fmt.Sprintf("ldg_safe_%02d", i)
		userID := fmt.Sprintf("u%02d", i)
		actor := &store.User{ID: userID}
		env.seedUser(userID, fmt.Sprintf("backup-path-%02d@example.com", i), false, true)
		env.seedLedger(internalID, userID, externalID)
		internalIDs = append(internalIDs, internalID)

		dbName := fmt.Sprintf("evil-db-%02d.sqlite3", i)
		dbRaw := []byte(fmt.Sprintf("DB-%02d", i))
		dbUpload, err := env.svc.UploadDB(ctx, actor, externalID, dbName, "application/octet-stream", dbRaw, "", "")
		if err != nil {
			t.Fatalf("UploadDB external_id %q: %v", externalID, err)
		}
		if dbUpload.ID == "" || dbUpload.LedgerID != externalID || dbUpload.Kind != "db" || dbUpload.FileName != dbName {
			t.Fatalf("UploadDB external_id %q response = %+v", externalID, dbUpload)
		}
		dbPath := backupStoragePath(t, env, dbUpload.ID)
		dbDir := filepath.Join(storageRoot, internalID, "db")
		assertPathWithinRoot(t, storageRoot, dbPath)
		if filepath.Dir(dbPath) != dbDir {
			t.Fatalf("UploadDB external_id %q stored dir = %q, want internal ledger dir %q", externalID, filepath.Dir(dbPath), dbDir)
		}
		if wantBase := dbUpload.ID + "_" + dbName; filepath.Base(dbPath) != wantBase {
			t.Fatalf("UploadDB external_id %q stored base = %q, want %q", externalID, filepath.Base(dbPath), wantBase)
		}
		if data, err := os.ReadFile(dbPath); err != nil || !bytes.Equal(data, dbRaw) {
			t.Fatalf("UploadDB external_id %q file = %q err=%v", externalID, data, err)
		}

		payload := pyjson.Object{{Key: "content", Value: fmt.Sprintf(`{"index":%d}`, i)}}
		snapUpload, err := env.svc.UploadSnapshot(ctx, actor, externalID, payload, nil, pyjson.Object{})
		if err != nil {
			t.Fatalf("UploadSnapshot external_id %q: %v", externalID, err)
		}
		if snapUpload.ID == "" || snapUpload.LedgerID != externalID || snapUpload.Kind != "snapshot" ||
			snapUpload.SnapshotID == nil || *snapUpload.SnapshotID == "" {
			t.Fatalf("UploadSnapshot external_id %q response = %+v", externalID, snapUpload)
		}
		snapPath := backupStoragePath(t, env, snapUpload.ID)
		snapDir := filepath.Join(storageRoot, internalID, "snapshot")
		assertPathWithinRoot(t, storageRoot, snapPath)
		if filepath.Dir(snapPath) != snapDir {
			t.Fatalf("UploadSnapshot external_id %q stored dir = %q, want internal ledger dir %q", externalID, filepath.Dir(snapPath), snapDir)
		}
		if filepath.Base(snapPath) != snapUpload.FileName {
			t.Fatalf("UploadSnapshot external_id %q stored base = %q, want artifact file name %q", externalID, filepath.Base(snapPath), snapUpload.FileName)
		}
		if data, err := os.ReadFile(snapPath); err != nil || int64(len(data)) != snapUpload.Size {
			t.Fatalf("UploadSnapshot external_id %q file size = %d err=%v, want %d", externalID, len(data), err, snapUpload.Size)
		}
	}

	// 旧实现会把恶意 external_id 直接拼进备份根：这些根外候选路径不得被本次上传创建。
	for _, externalID := range maliciousExternalIDs {
		for _, kind := range []string{"db", "snapshot"} {
			candidate := filepath.Join(storageRoot, externalID, kind)
			inside := false
			if rel, err := filepath.Rel(storageRoot, candidate); err == nil && !filepath.IsAbs(rel) &&
				rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				inside = true
			}
			if inside {
				continue
			}
			if _, err := os.Stat(candidate); err == nil {
				t.Fatalf("external_id %q touched path outside backup root: %s", externalID, candidate)
			}
		}
	}
	assertBackupDirNames(t, area, "nested")
	assertBackupDirNames(t, filepath.Join(area, "nested"), "backups")
	assertBackupDirNames(t, storageRoot, internalIDs...)
	for _, internalID := range internalIDs {
		assertBackupDirNames(t, filepath.Join(storageRoot, internalID), "db", "snapshot")
	}
}

func TestBackupUploadsRejectUnsafeInternalLedgerID(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	area := t.TempDir()
	storageRoot := filepath.Join(area, "nested", "backups")
	env.cfg.BackupStorageDir = storageRoot
	env.seedUser("u-unsafe", "backup-unsafe-internal@example.com", false, true)
	env.seedLedger("../escape-internal", "u-unsafe", "EXT-OK")
	actor := &store.User{ID: "u-unsafe"}

	_, err := env.svc.UploadDB(ctx, actor, "EXT-OK", "db.sqlite3", "application/octet-stream", []byte("X"), "", "")
	apiErr, ok := errors.AsType[*httpx.APIError](err)
	if !ok || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "Internal server error" {
		t.Fatalf("UploadDB unsafe internal ledger id error = %v, want 500 Internal server error", err)
	}
	_, err = env.svc.UploadSnapshot(ctx, actor, "EXT-OK",
		pyjson.Object{{Key: "content", Value: `{"items":[]}`}}, nil, pyjson.Object{})
	apiErr, ok = errors.AsType[*httpx.APIError](err)
	if !ok || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "Internal server error" {
		t.Fatalf("UploadSnapshot unsafe internal ledger id error = %v, want 500 Internal server error", err)
	}
	for _, table := range []string{"backup_artifacts", "backup_snapshots"} {
		var count int
		if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("unsafe internal ledger id created %d rows in %s", count, table)
		}
	}
	if _, err := os.Stat(filepath.Join(area, "nested", "escape-internal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe internal ledger id created directory outside root: %v", err)
	}
	assertBackupDirNames(t, area, "nested")
	assertBackupDirNames(t, filepath.Join(area, "nested"), "backups")
	assertBackupDirNames(t, storageRoot)
}

func TestBackupUploadsSeparateSameExternalIDAcrossUsers(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	storageRoot := env.cfg.BackupStorageDir
	env.seedUser("u-same-a", "backup-same-a@example.com", false, true)
	env.seedUser("u-same-b", "backup-same-b@example.com", false, true)
	env.seedLedger("ldg_same_a", "u-same-a", "SAME-EXT")
	env.seedLedger("ldg_same_b", "u-same-b", "SAME-EXT")

	rows := []struct {
		userID     string
		internalID string
		content    []byte
		owner      string
	}{
		{userID: "u-same-a", internalID: "ldg_same_a", content: []byte("DB-A"), owner: "a"},
		{userID: "u-same-b", internalID: "ldg_same_b", content: []byte("DB-B"), owner: "b"},
	}
	seenPaths := make(map[string]bool)
	seenSnapshots := make(map[string]bool)
	for _, row := range rows {
		actor := &store.User{ID: row.userID}
		dbUpload, err := env.svc.UploadDB(ctx, actor, "SAME-EXT", "same.sqlite3", "application/octet-stream", row.content, "", "")
		if err != nil {
			t.Fatalf("UploadDB %s: %v", row.userID, err)
		}
		if dbUpload.LedgerID != "SAME-EXT" {
			t.Fatalf("UploadDB %s LedgerID = %q, want external id SAME-EXT", row.userID, dbUpload.LedgerID)
		}
		dbPath := backupStoragePath(t, env, dbUpload.ID)
		if wantDir := filepath.Join(storageRoot, row.internalID, "db"); filepath.Dir(dbPath) != wantDir {
			t.Fatalf("UploadDB %s dir = %q, want %q", row.userID, filepath.Dir(dbPath), wantDir)
		}
		if seenPaths[dbPath] {
			t.Fatalf("UploadDB %s reused artifact path %q", row.userID, dbPath)
		}
		seenPaths[dbPath] = true
		if data, err := os.ReadFile(dbPath); err != nil || !bytes.Equal(data, row.content) {
			t.Fatalf("UploadDB %s file = %q err=%v", row.userID, data, err)
		}
		var artifactLedgerID string
		if err := env.st.DB().QueryRowContext(ctx, `SELECT ledger_id FROM backup_artifacts WHERE id = ?`, dbUpload.ID).
			Scan(&artifactLedgerID); err != nil {
			t.Fatalf("read db artifact ledger id: %v", err)
		}
		if artifactLedgerID != row.internalID {
			t.Fatalf("UploadDB %s artifact ledger_id = %q, want %q", row.userID, artifactLedgerID, row.internalID)
		}

		snapUpload, err := env.svc.UploadSnapshot(ctx, actor, "SAME-EXT",
			pyjson.Object{{Key: "content", Value: fmt.Sprintf(`{"owner":%q}`, row.owner)}}, nil, pyjson.Object{})
		if err != nil {
			t.Fatalf("UploadSnapshot %s: %v", row.userID, err)
		}
		if snapUpload.LedgerID != "SAME-EXT" || snapUpload.SnapshotID == nil {
			t.Fatalf("UploadSnapshot %s response = %+v", row.userID, snapUpload)
		}
		snapPath := backupStoragePath(t, env, snapUpload.ID)
		if wantDir := filepath.Join(storageRoot, row.internalID, "snapshot"); filepath.Dir(snapPath) != wantDir {
			t.Fatalf("UploadSnapshot %s dir = %q, want %q", row.userID, filepath.Dir(snapPath), wantDir)
		}
		if seenPaths[snapPath] {
			t.Fatalf("UploadSnapshot %s reused artifact path %q", row.userID, snapPath)
		}
		seenPaths[snapPath] = true
		if seenSnapshots[*snapUpload.SnapshotID] {
			t.Fatalf("UploadSnapshot %s reused snapshot id %q", row.userID, *snapUpload.SnapshotID)
		}
		seenSnapshots[*snapUpload.SnapshotID] = true
		var snapArtifactLedgerID, snapshotLedgerID string
		if err := env.st.DB().QueryRowContext(ctx, `SELECT ledger_id FROM backup_artifacts WHERE id = ?`, snapUpload.ID).
			Scan(&snapArtifactLedgerID); err != nil {
			t.Fatalf("read snapshot artifact ledger id: %v", err)
		}
		if err := env.st.DB().QueryRowContext(ctx, `SELECT ledger_id FROM backup_snapshots WHERE id = ?`, *snapUpload.SnapshotID).
			Scan(&snapshotLedgerID); err != nil {
			t.Fatalf("read snapshot ledger id: %v", err)
		}
		if snapArtifactLedgerID != row.internalID || snapshotLedgerID != row.internalID {
			t.Fatalf("UploadSnapshot %s artifact ledger_id=%q snapshot ledger_id=%q, want %q",
				row.userID, snapArtifactLedgerID, snapshotLedgerID, row.internalID)
		}
	}
}

func TestBackupUploadsNormalExternalIDPathAndLegacyArtifacts(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	storageRoot := env.cfg.BackupStorageDir
	env.seedUser("u-normal", "backup-normal@example.com", false, true)
	env.seedLedger("ldg_normal", "u-normal", "EXT-BK")
	actor := &store.User{ID: "u-normal"}

	dbUpload, err := env.svc.UploadDB(ctx, actor, "EXT-BK", "weird/na:me?.sqlite3", "application/octet-stream", []byte("SQLDATA"), "", "")
	if err != nil {
		t.Fatalf("UploadDB normal: %v", err)
	}
	if dbUpload.LedgerID != "EXT-BK" || dbUpload.Kind != "db" || dbUpload.FileName != "na_me_.sqlite3" {
		t.Fatalf("UploadDB normal response = %+v", dbUpload)
	}
	dbPath := backupStoragePath(t, env, dbUpload.ID)
	if wantDir := filepath.Join(storageRoot, "ldg_normal", "db"); filepath.Dir(dbPath) != wantDir {
		t.Fatalf("UploadDB normal dir = %q, want %q", filepath.Dir(dbPath), wantDir)
	}
	if wantBase := dbUpload.ID + "_na_me_.sqlite3"; filepath.Base(dbPath) != wantBase {
		t.Fatalf("UploadDB normal base = %q, want %q", filepath.Base(dbPath), wantBase)
	}

	snapUpload, err := env.svc.UploadSnapshot(ctx, actor, "EXT-BK",
		pyjson.Object{{Key: "content", Value: `{"items":[]}`}}, nil, pyjson.Object{})
	if err != nil {
		t.Fatalf("UploadSnapshot normal: %v", err)
	}
	if snapUpload.LedgerID != "EXT-BK" || snapUpload.SnapshotID == nil {
		t.Fatalf("UploadSnapshot normal response = %+v", snapUpload)
	}
	snapPath := backupStoragePath(t, env, snapUpload.ID)
	if wantDir := filepath.Join(storageRoot, "ldg_normal", "snapshot"); filepath.Dir(snapPath) != wantDir {
		t.Fatalf("UploadSnapshot normal dir = %q, want %q", filepath.Dir(snapPath), wantDir)
	}
	if !strings.HasPrefix(snapUpload.FileName, "EXT-BK-") || !strings.HasSuffix(snapUpload.FileName, ".json") ||
		filepath.Base(snapPath) != snapUpload.FileName {
		t.Fatalf("UploadSnapshot normal file name = %q stored %q", snapUpload.FileName, snapPath)
	}
	if _, err := os.Stat(filepath.Join(storageRoot, "EXT-BK")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("normal upload created legacy external_id directory: %v", err)
	}

	// 旧版本已落库的 external_id 路径不受新上传布局影响：列表仍按账本返回，文件仍可读。
	legacyDir := filepath.Join(storageRoot, "EXT-BK-legacy", "db")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	legacyRaw := []byte("LEGACY-DB")
	legacyPath := filepath.Join(legacyDir, "legacy-art_old.sqlite3")
	if err := os.WriteFile(legacyPath, legacyRaw, 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}
	sum := sha256.Sum256(legacyRaw)
	env.exec(`INSERT INTO backup_artifacts(
		id, user_id, ledger_id, kind, file_name, storage_path, content_type,
		checksum_sha256, size_bytes, metadata_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy-art", "u-normal", "ldg_normal", "db", "old.sqlite3", legacyPath, "application/octet-stream",
		hex.EncodeToString(sum[:]), len(legacyRaw), `{"note":"legacy"}`, store.FormatTime(env.now))

	artifacts, err := env.svc.ListArtifacts(ctx, actor, "EXT-BK", nil, 10)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	if len(artifacts) != 3 {
		t.Fatalf("ListArtifacts returned %d artifacts, want 3: %+v", len(artifacts), artifacts)
	}
	var foundLegacy bool
	for _, artifact := range artifacts {
		if artifact.ID != "legacy-art" {
			continue
		}
		foundLegacy = true
		if artifact.LedgerID != "EXT-BK" || artifact.FileName != "old.sqlite3" ||
			artifact.Note == nil || *artifact.Note != "legacy" || artifact.Size != int64(len(legacyRaw)) {
			t.Fatalf("legacy artifact listing = %+v", artifact)
		}
	}
	if !foundLegacy {
		t.Fatalf("ListArtifacts missing legacy artifact: %+v", artifacts)
	}
	if got := backupStoragePath(t, env, "legacy-art"); got != legacyPath {
		t.Fatalf("legacy storage_path changed = %q, want %q", got, legacyPath)
	}
	if data, err := os.ReadFile(legacyPath); err != nil || !bytes.Equal(data, legacyRaw) {
		t.Fatalf("legacy file read = %q err=%v", data, err)
	}
}
