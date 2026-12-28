package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Ledgers 对应 GET /sync/ledgers：列出调用方可见且有变更、未软删的账本元信息。
func (e *Engine) Ledgers(ctx context.Context, userID string) ([]LedgerOut, error) {
	now := e.now()
	out := make([]LedgerOut, 0)
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := e.access.LedgersForUserTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		for _, ledger := range access {
			var lastSnapshotAction sql.NullString
			err := tx.QueryRowContext(ctx, `
				SELECT action FROM change_log
				WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
				ORDER BY seq DESC LIMIT 1`, ledger.ID).Scan(&lastSnapshotAction)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("读账本 tombstone：%w", err)
			}
			if lastSnapshotAction.Valid && lastSnapshotAction.String == ActionDelete {
				continue
			}
			var latestChangeID int64
			if err := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0) FROM change_log WHERE ledger_id = ?`,
				ledger.ID).Scan(&latestChangeID); err != nil {
				return fmt.Errorf("读账本最新变更：%w", err)
			}
			if latestChangeID == 0 {
				continue
			}
			var updatedRaw sql.NullString
			err = tx.QueryRowContext(ctx, `
				SELECT updated_at FROM change_log WHERE ledger_id = ?
				ORDER BY seq DESC LIMIT 1`, ledger.ID).Scan(&updatedRaw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("读账本更新时间：%w", err)
			}
			updatedAt := formatTimestamp(now)
			if updatedRaw.Valid && updatedRaw.String != "" {
				if t, err := parseStoredTime(updatedRaw.String); err == nil {
					updatedAt = formatTimestamp(t)
				} else {
					updatedAt = updatedRaw.String
				}
			}
			var txCount int64
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`,
				ledger.ID).Scan(&txCount); err != nil {
				return fmt.Errorf("统计账本交易数：%w", err)
			}
			out = append(out, LedgerOut{
				LedgerID:      ledger.ExternalID,
				Path:          ledger.ExternalID,
				UpdatedAt:     updatedAt,
				Size:          512 + txCount*300,
				Metadata:      map[string]any{"source": "lazy_rebuild"},
				Role:          "owner",
				MonthStartDay: ledger.MonthStartDay,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
