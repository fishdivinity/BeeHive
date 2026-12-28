package write

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/payload"
)

// TestWriteIdempotencyKeepsPayloadBytes 锁住写入幂等同回放路径的载荷字节：
// 首次写入的 change_log/entity 字节一致，重复编码不变，回放不再落库。
func TestWriteIdempotencyKeepsPayloadBytes(t *testing.T) {
	env := newTestEnv(t)
	req := txCreatePayload()
	req["amount"] = 38.0
	req["note"] = "中文<&>"
	req["happened_at"] = "2026-05-01T00:00:00+00:00"

	first := env.createTx("byte-key", req)
	if first.EntityID == nil {
		t.Fatal("first write missing entity id")
	}
	txID := *first.EntityID
	readRaw := func() (changeRaw, entityRaw string, changeCount int) {
		t.Helper()
		if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log`).Scan(&changeCount); err != nil {
				return err
			}
			if err := tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log
				WHERE entity_type='transaction' AND entity_sync_id=? ORDER BY seq DESC LIMIT 1`, txID).
				Scan(&changeRaw); err != nil {
				return err
			}
			return tx.QueryRowContext(env.ctx, `SELECT payload FROM entity
				WHERE entity_type='transaction' AND sync_id=?`, txID).Scan(&entityRaw)
		}); err != nil {
			t.Fatalf("read raw payloads: %v", err)
		}
		return changeRaw, entityRaw, changeCount
	}
	changeRaw, entityRaw, changeCount := readRaw()
	if changeRaw == "" || changeRaw != entityRaw {
		t.Fatalf("stored payload bytes mismatch:\n change %q\n entity %q", changeRaw, entityRaw)
	}
	view, err := payload.Identity().Decode([]byte(changeRaw))
	if err != nil {
		t.Fatalf("decode stored payload: %v", err)
	}
	reencoded, err := payload.Identity().Encode(view)
	if err != nil {
		t.Fatalf("encode decoded payload: %v", err)
	}
	if string(reencoded) != changeRaw {
		t.Fatalf("re-encoded bytes changed:\n got %s\nwant %s", reencoded, changeRaw)
	}

	replay := env.createTx("byte-key", req)
	if !replay.IdempotencyReplayed || replay.NewChangeID != first.NewChangeID {
		t.Fatalf("replay metadata = %+v, first = %+v", replay, first)
	}
	changeRawAfter, entityRawAfter, changeCountAfter := readRaw()
	if changeCountAfter != changeCount {
		t.Fatalf("replay wrote change rows: before=%d after=%d", changeCount, changeCountAfter)
	}
	if changeRawAfter != changeRaw || entityRawAfter != entityRaw {
		t.Fatalf("replay changed stored bytes:\nchange %s -> %s\nentity %s -> %s",
			changeRaw, changeRawAfter, entityRaw, entityRawAfter)
	}
}

// TestImportExecutionKeepsStablePayloadBytes 确认导入执行生成的事件也走同一编码边界，
// 落库字节可重复编解码且与 entity 镜像一致。
func TestImportExecutionKeepsStablePayloadBytes(t *testing.T) {
	env := newTestEnv(t)
	amount, err := importdata.ParseDecimal("12.34")
	if err != nil {
		t.Fatalf("parse amount: %v", err)
	}
	note := "导入中文<&>"
	row := importdata.ImportTransaction{
		TxType: "expense", Amount: amount, HappenedAt: env.now.Add(-1 * time.Hour),
		Note: &note, TagNames: []string{"午餐"}, SourceRowNumber: 2,
	}
	res, err := env.eng.ExecuteImport(env.ctx, Scope{
		UserID: testUser1, DeviceID: "d-web", LedgerExternalID: testLedger,
	}, ImportInput{
		Transactions: []importdata.ImportTransaction{row}, DedupStrategy: "insert_all",
	}, func(string, int, int, int) error { return nil })
	if err != nil {
		t.Fatalf("ExecuteImport: %v", err)
	}
	if res.CreatedTxCount != 1 {
		t.Fatalf("created tx = %d, want 1", res.CreatedTxCount)
	}
	var changeRaw, entityRaw, txID string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `SELECT entity_sync_id, payload FROM change_log
			WHERE entity_type='transaction' ORDER BY seq DESC LIMIT 1`).Scan(&txID, &changeRaw); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM entity
			WHERE entity_type='transaction' AND sync_id=?`, txID).Scan(&entityRaw)
	}); err != nil {
		t.Fatalf("read imported payloads: %v", err)
	}
	if changeRaw != entityRaw {
		t.Fatalf("imported entity payload != change payload:\n entity %s\n change %s", entityRaw, changeRaw)
	}
	view, err := payload.Identity().Decode([]byte(changeRaw))
	if err != nil {
		t.Fatalf("decode imported payload: %v", err)
	}
	reencoded, err := payload.Identity().Encode(view)
	if err != nil {
		t.Fatalf("encode imported payload: %v", err)
	}
	if string(reencoded) != changeRaw {
		t.Fatalf("imported bytes changed on re-encode:\n got %s\nwant %s", reencoded, changeRaw)
	}
	if got, _ := view.Fields()["note"].(string); !strings.Contains(got, "导入中文") {
		t.Fatalf("imported payload lost note: %v", view.Fields()["note"])
	}
}
