package sync

import (
	"context"
	"database/sql"

	"github.com/fishdivinity/beehive/internal/store"
)

// sqlReceiptStore 把幂等回执写进调用方事务，随整批提交或回滚。
type sqlReceiptStore struct{}

func (sqlReceiptStore) GetReceipt(ctx context.Context, tx *sql.Tx, deviceID, operationID string) (*Receipt, error) {
	r, err := store.GetSyncReceiptTx(ctx, tx, deviceID, operationID)
	if err != nil || r == nil {
		return nil, err
	}
	return &Receipt{
		DeviceID:     r.DeviceID,
		OperationID:  r.OperationID,
		ChangeID:     r.ChangeID,
		LedgerID:     r.LedgerID,
		EntityType:   r.EntityType,
		EntitySyncID: r.EntitySyncID,
		Action:       r.Action,
	}, nil
}

func (sqlReceiptStore) PutReceipt(ctx context.Context, tx *sql.Tx, r *Receipt) error {
	return store.PutSyncReceiptTx(ctx, tx, &store.SyncReceipt{
		DeviceID:     r.DeviceID,
		OperationID:  r.OperationID,
		ChangeID:     r.ChangeID,
		LedgerID:     r.LedgerID,
		EntityType:   r.EntityType,
		EntitySyncID: r.EntitySyncID,
		Action:       r.Action,
	})
}
