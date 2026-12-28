package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SyncReceipt 是 sync_operation_receipts 的一行；LedgerID 为内部账本 id，
// user-global 变更为 nil。
type SyncReceipt struct {
	DeviceID     string
	OperationID  string
	ChangeID     int64
	LedgerID     *string
	EntityType   string
	EntitySyncID string
	Action       string
}

// GetSyncReceiptTx 在调用方事务里读幂等回执；不存在返回 (nil, nil)。
func GetSyncReceiptTx(ctx context.Context, tx *sql.Tx, deviceID, operationID string) (*SyncReceipt, error) {
	var (
		r        SyncReceipt
		ledgerID sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT device_id, operation_id, change_id, ledger_id, entity_type, entity_sync_id, action
		FROM sync_operation_receipts
		WHERE device_id = ? AND operation_id = ?`, deviceID, operationID).Scan(
		&r.DeviceID, &r.OperationID, &r.ChangeID, &ledgerID, &r.EntityType, &r.EntitySyncID, &r.Action)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读幂等回执：%w", err)
	}
	if ledgerID.Valid {
		v := ledgerID.String
		r.LedgerID = &v
	}
	return &r, nil
}

// PutSyncReceiptTx 在调用方事务里写幂等回执。
func PutSyncReceiptTx(ctx context.Context, tx *sql.Tx, r *SyncReceipt) error {
	var ledgerID any
	if r.LedgerID != nil {
		ledgerID = *r.LedgerID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_operation_receipts(
			device_id, operation_id, change_id, ledger_id, entity_type, entity_sync_id, action)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, r.DeviceID, r.OperationID, r.ChangeID, ledgerID,
		r.EntityType, r.EntitySyncID, r.Action); err != nil {
		return fmt.Errorf("写幂等回执：%w", err)
	}
	return nil
}
