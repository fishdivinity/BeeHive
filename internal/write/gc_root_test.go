package write

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestWriteGCEngineHonorsAttachmentStorageRoot(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	insideDir := filepath.Join(root, "u1", "ab")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(insideDir, "in.bin")
	outside := filepath.Join(outsideDir, "secret.txt")
	for _, path := range []string{inside, outside} {
		if err := os.WriteFile(path, []byte("gc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := newTestEnv(t, WithAttachmentStorageRoot(root))
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(env.ctx, `
			INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, storage_path, attachment_kind, created_at)
			VALUES ('af-in', ?, ?, 'sha-in', 2, ?, 'transaction', ?),
			       ('af-out', ?, ?, 'sha-out', 6, ?, 'transaction', ?)`,
			testLedgerI, testUser1, inside, store.FormatTime(env.now),
			testLedgerI, testUser1, outside, store.FormatTime(env.now),
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(env.ctx, `
			INSERT INTO read_tx_projection(
				ledger_id, sync_id, user_id, tx_type, amount, happened_at,
				attachments_json, source_change_id)
			VALUES (?, 'tx-gc', ?, 'expense', 1, ?, ?, 1)`,
			testLedgerI, testUser1, store.FormatTime(env.now),
			`[{"cloudFileId":"af-in","fileName":"in.bin"},{"cloudFileId":"af-out","fileName":"secret.txt"}]`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/tx-gc", "DELETE", "")
	if _, err := env.eng.DeleteTransaction(env.ctx, sc, "tx-gc", map[string]any{}); err != nil {
		t.Fatalf("delete transaction: %v", err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside attachment should be removed: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside attachment must not be removed: %v", err)
	}
	var rows int
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM attachment_files WHERE id IN ('af-in','af-out')`).Scan(&rows)
	}); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("attachment rows should still be deleted by GC, got %d", rows)
	}
}
