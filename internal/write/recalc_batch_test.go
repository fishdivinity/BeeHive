package write

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestLedgerRecalcAcrossBatchesAndConcurrentWrite(t *testing.T) {
	env := newTestEnv(t)
	const txCount = ledgerRecalcBatchSize + 37
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		for i := range txCount {
			if _, err := tx.ExecContext(env.ctx, `
				INSERT INTO read_tx_projection(
					ledger_id, sync_id, user_id, tx_type, amount, happened_at,
					currency_code, native_amount, tx_index, exclude_from_stats, exclude_from_budget,
					created_by_user_id, source_change_id)
				VALUES (?, ?, ?, 'expense', 12.5, ?, 'CNY', NULL, ?, 0, 0, ?, 0)`,
				testLedgerI, fmt.Sprintf("sync-%04d", i), testUser1,
				store.FormatTime(env.now.Add(-time.Duration(i)*time.Minute)), i, testUser1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed projection: %v", err)
	}
	sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/meta", "PATCH", "")
	var recalcErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, recalcErr = env.eng.UpdateLedgerMeta(env.ctx, sc, map[string]any{"currency": "USD"})
	})
	var createdErr error
	wg.Go(func() {
		_, createdErr = env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""),
			map[string]any{"tx_type": "income", "amount": 7.0, "happened_at": "2026-05-02T00:00:00+00:00"})
	})
	wg.Wait()
	if recalcErr != nil || createdErr != nil {
		t.Fatalf("concurrent writes: recalc=%v create=%v", recalcErr, createdErr)
	}
	var nullNative, mismatched int
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `
			SELECT COUNT(*) FROM read_tx_projection
			WHERE ledger_id = ? AND sync_id LIKE 'sync-%' AND (native_amount IS NULL OR currency_code <> 'CNY')`,
			testLedgerI).Scan(&nullNative); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `
			SELECT COUNT(*) FROM read_tx_projection
			WHERE ledger_id = ? AND sync_id LIKE 'sync-%' AND ABS(native_amount - 12.5) > 1e-9`,
			testLedgerI).Scan(&mismatched)
	}); err != nil {
		t.Fatal(err)
	}
	if nullNative != 0 || mismatched != 0 {
		t.Fatalf("recalc projection: null/currency=%d mismatched=%d", nullNative, mismatched)
	}
	var events, total int
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `
			SELECT COUNT(*) FROM change_log
			WHERE entity_type = 'transaction' AND action = 'upsert' AND entity_sync_id LIKE 'sync-%'`).Scan(&events); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, testLedgerI).Scan(&total)
	}); err != nil {
		t.Fatal(err)
	}
	if events != txCount || total != txCount+1 {
		t.Fatalf("after concurrent write: events=%d want %d total=%d want %d", events, txCount, total, txCount+1)
	}
}
