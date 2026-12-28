package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// 通道与动作的取值。
//
// scope=user 的变更走 __user_global__ 通道，ledger_id 为空：客户端靠这个
// 非空通道标识决定要不要去 pull，空 ledgerId 的推送它完全忽略。
const (
	ScopeLedger = "ledger"
	ScopeUser   = "user"

	ActionUpsert = "upsert"
	ActionDelete = "delete"
)

// Change 是 change_log 的一行，也是 pull 直接吐给客户端的单位。
type Change struct {
	Seq          int64
	Scope        string
	ScopeKey     string
	LedgerID     *string
	UserID       string
	EntityType   string
	EntitySyncID string
	Action       string
	Payload      []byte
	UpdatedAt    time.Time
	// UpdatedByDeviceID 可空：上游 SyncChange 该列可空，服务端 restore 没带
	// device_id 时写 NULL；pull 用 NULL-safe 比较，NULL 行对所有设备可见。
	UpdatedByDeviceID *string
	UpdatedByUserID   *string
}

// Append 追加一条变更。
//
// Seq 为 0 时自动取号；非 0 时按给定值写入，供 ETL 重放保留原始顺序。
// 只 INSERT：任何对已有行的 UPDATE 都可能让客户端的 cursor 回退或复读。
func Append(ctx context.Context, tx *sql.Tx, c *Change) error {
	if c.Seq == 0 {
		seq, err := NextSeq(ctx, tx, SeqChangeLog)
		if err != nil {
			return err
		}
		c.Seq = seq
	} else if _, err := tx.ExecContext(ctx, `
		INSERT INTO seq_counter(name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = MAX(seq_counter.value, excluded.value)`,
		SeqChangeLog, c.Seq); err != nil {
		// 显式序号来自 ETL 重放：把计数器抬到不低于它，否则后续自动取号会撞上重放出来的序号。
		return fmt.Errorf("抬高序号计数器到 %d：%w", c.Seq, err)
	}
	var ledgerID any
	if c.LedgerID != nil {
		ledgerID = *c.LedgerID
	}
	var deviceID, userID any
	if c.UpdatedByDeviceID != nil {
		deviceID = *c.UpdatedByDeviceID
	}
	if c.UpdatedByUserID != nil {
		userID = *c.UpdatedByUserID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type,
			entity_sync_id, action, payload, updated_at, updated_by_device_id, updated_by_user_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Seq, c.Scope, c.ScopeKey, ledgerID, c.UserID, c.EntityType,
		c.EntitySyncID, c.Action, string(c.Payload), FormatTime(c.UpdatedAt),
		deviceID, userID, FormatTime(time.Now())); err != nil {
		return fmt.Errorf("追加变更 seq=%d：%w", c.Seq, err)
	}
	return nil
}

// MaxSeq 返回事件流里最大的序号；空表返回 0。
//
// 它同时是"/sync/full 遇到没有任何变更的账本要返回空快照"的判据。
func MaxSeq(ctx context.Context, q queryer) (int64, error) {
	var seq int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM change_log`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读最大序号：%w", err)
	}
	return seq, nil
}

// LatestSeq 返回某实体最新一条变更的序号；没有则 0。
func LatestSeq(ctx context.Context, q queryer, scopeKey, entityType, syncID string) (int64, error) {
	var seq int64
	if err := q.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(seq), 0) FROM change_log
		WHERE scope_key = ? AND entity_type = ? AND entity_sync_id = ?`,
		scopeKey, entityType, syncID).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读实体最新序号：%w", err)
	}
	return seq, nil
}
