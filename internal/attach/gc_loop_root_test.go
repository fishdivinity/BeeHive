package attach

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestGCLoopExpireHonorsStorageRoot(t *testing.T) {
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	owner := e.users["owner"]
	inside := writeGCFile(t, filepath.Join(e.root, "u1"), "in.bin")
	outsideDir := t.TempDir()
	outside := writeGCFile(t, outsideDir, "secret.txt")
	now := e.now.Add(25 * time.Hour)

	insert := func(id, syncID, storagePath string) {
		t.Helper()
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO attachment_files(id,ledger_id,user_id,sha256,size_bytes,storage_path,attachment_kind,created_at)
			VALUES (?, 'l-1', ?, ?, 2, ?, 'transaction', ?)`,
			id, owner, id, storagePath, store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert attachment %s: %v", id, err)
		}
		pending, err := json.Marshal(map[string][]string{id: {filepath.Base(storagePath)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
			(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,
			 pending_attachment_gc_json,attachment_gc_after,source_change_id)
			VALUES ('l-1',?,?,'expense',1,?,'[]',?,?,1)`,
			syncID, owner, store.FormatTime(e.now), string(pending), store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert projection %s: %v", syncID, err)
		}
	}
	insert("f-in", "tx-in", inside)
	insert("f-out", "tx-out", outside)

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	loop := NewGCLoop(e.st,
		WithGCLoopStorageRoot(e.root),
		WithGCLoopLogger(logger),
		WithGCLoopClock(func() time.Time { return now }))
	n, err := loop.RunOnce(ctx)
	if err != nil || n != 2 {
		t.Fatalf("RunOnce = %d err=%v", n, err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside file should be expired: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file must survive delayed GC: %v", err)
	}
	if !strings.Contains(logs.String(), "outside storage root") {
		t.Fatalf("expected outside-root warning, got %q", logs.String())
	}
	var rows int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id IN ('f-in','f-out')`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("attachment rows after expire = %d err=%v", rows, err)
	}
}

// TestGCLoopEmptyRootFallsBackToDefaultRoot 验证传入空存储根（空
// ATTACHMENT_STORAGE_DIR）时延迟 GC 仍按默认附件根校验并跳过根外路径。
func TestGCLoopEmptyRootFallsBackToDefaultRoot(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	owner := e.users["owner"]
	inside := writeGCFile(t, filepath.Join(work, "data", "attachments", "u1"), "in.bin")
	outside := writeGCFile(t, t.TempDir(), "secret.txt")
	now := e.now.Add(25 * time.Hour)
	insert := func(id, syncID, storagePath string) {
		t.Helper()
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO attachment_files(id,ledger_id,user_id,sha256,size_bytes,storage_path,attachment_kind,created_at)
			VALUES (?, 'l-1', ?, ?, 2, ?, 'transaction', ?)`,
			id, owner, id, storagePath, store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert attachment %s: %v", id, err)
		}
		pending, err := json.Marshal(map[string][]string{id: {filepath.Base(storagePath)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
			(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,
			 pending_attachment_gc_json,attachment_gc_after,source_change_id)
			VALUES ('l-1',?,?,'expense',1,?,'[]',?,?,1)`,
			syncID, owner, store.FormatTime(e.now), string(pending), store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert projection %s: %v", syncID, err)
		}
	}
	insert("f-in", "tx-in", inside)
	insert("f-out", "tx-out", outside)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	loop := NewGCLoop(e.st,
		WithGCLoopStorageRoot(""),
		WithGCLoopLogger(logger),
		WithGCLoopClock(func() time.Time { return now }))
	if n, err := loop.RunOnce(ctx); err != nil || n != 2 {
		t.Fatalf("RunOnce = %d err=%v", n, err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside default-root file should be expired: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file must survive delayed GC: %v", err)
	}
	if !strings.Contains(logs.String(), "outside storage root") {
		t.Fatalf("expected outside-root warning, got %q", logs.String())
	}
}
