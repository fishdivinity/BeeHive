package sync

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// ClockSkewAllowance 是入站 updated_at 可领先服务端时钟的上限。
// 没有这个上限，客户端时钟超前的设备会永远赢 LWW，覆盖其它设备的合法写入。
const ClockSkewAllowance = 5 * time.Second

// ClampIncoming 把入站时间钳到 now + 5s。
func ClampIncoming(raw, now time.Time) time.Time {
	raw = raw.UTC()
	maxAllowed := now.UTC().Add(ClockSkewAllowance)
	if raw.After(maxAllowed) {
		return maxAllowed
	}
	return raw
}

// LWWOutcome 是纯判定结果，不触碰数据库。
type LWWOutcome string

const (
	OutcomeAccept   LWWOutcome = "accept"
	OutcomeReplay   LWWOutcome = "replay"
	OutcomeConflict LWWOutcome = "conflict"
)

// LWWDecision 描述一条入站 change 的判定。
type LWWDecision struct {
	Outcome LWWOutcome
	Reason  string
}

// LWWInput 是纯判定输入；Existing 是同一作用域下该实体最新一条 change。
type LWWInput struct {
	Existing             *store.Change
	IncomingUpdatedAt    time.Time
	IncomingDeviceID     string
	Action               string
	EntityType           string
	Payload              map[string]any
	RestoreAfterChangeID *int64
	OperationID          string
	TransactionMoved     bool
}

// CompareVersion 返回 (updated_at, device_id) 元组的比较结果：-1 小于，0 相等，1 大于。
func CompareVersion(aTime time.Time, aDevice string, bTime time.Time, bDevice string) int {
	at := aTime.UTC()
	bt := bTime.UTC()
	if at.Before(bt) {
		return -1
	}
	if at.After(bt) {
		return 1
	}
	if aDevice < bDevice {
		return -1
	}
	if aDevice > bDevice {
		return 1
	}
	return 0
}

// DecideLWW 按上游 push.py 的顺序规则决定优先级。
//
// 原因优先级与上游一致：restore_version_mismatch 先于 entity_deleted /
// restore_deleted_transaction，二者又先于 lww_rejected_older_change。
func DecideLWW(in LWWInput) LWWDecision {
	existing := in.Existing
	if in.RestoreAfterChangeID != nil {
		matches := existing != nil &&
			existing.Action == ActionDelete &&
			existing.Seq == *in.RestoreAfterChangeID &&
			in.Action == ActionUpsert
		if !matches {
			return LWWDecision{Outcome: OutcomeConflict, Reason: ReasonRestoreVersionMismatch}
		}
	}
	conflictReason := ""
	if existing != nil && existing.Action == ActionDelete && in.Action == ActionUpsert {
		switch in.EntityType {
		case "transaction", "category", "tag", "account", "budget":
			if in.EntityType == "transaction" && isRestoredSnapshot(in.Payload) {
				conflictReason = ReasonRestoreDeletedTransaction
			} else if in.RestoreAfterChangeID == nil {
				conflictReason = ReasonEntityDeleted
			}
		}
	}
	if conflictReason == "" && in.TransactionMoved {
		conflictReason = ReasonTransactionMoved
	}
	if conflictReason == "" && existing != nil {
		exDevice := ""
		if existing.UpdatedByDeviceID != nil {
			exDevice = *existing.UpdatedByDeviceID
		}
		if CompareVersion(existing.UpdatedAt, exDevice, in.IncomingUpdatedAt, in.IncomingDeviceID) > 0 {
			conflictReason = ReasonLWWRejectedOlderChange
		}
	}
	if conflictReason != "" {
		return LWWDecision{Outcome: OutcomeConflict, Reason: conflictReason}
	}
	if in.OperationID == "" && existing != nil {
		exDevice := ""
		if existing.UpdatedByDeviceID != nil {
			exDevice = *existing.UpdatedByDeviceID
		}
		if CompareVersion(existing.UpdatedAt, exDevice, in.IncomingUpdatedAt, in.IncomingDeviceID) == 0 {
			return LWWDecision{Outcome: OutcomeReplay}
		}
	}
	return LWWDecision{Outcome: OutcomeAccept}
}

func isRestoredSnapshot(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	v, ok := payload["restoredSnapshot"]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// latestChangeFor 读取 LWW 作用域内该实体的最新一条变更；无则 nil。
func latestChangeFor(ctx context.Context, tx *sql.Tx, scope, scopeKey, ledgerID, userID, entityType, syncID string) (*store.Change, error) {
	var (
		row     store.Change
		ledger  sql.NullString
		device  sql.NullString
		actor   sql.NullString
		payload string
		updated string
	)
	var err error
	if scope == ScopeUser {
		err = tx.QueryRowContext(ctx, `
			SELECT seq, scope, scope_key, ledger_id, user_id, entity_type,
				entity_sync_id, action, payload, updated_at, updated_by_device_id, updated_by_user_id
			FROM change_log
			WHERE user_id = ? AND scope = 'user' AND entity_type = ? AND entity_sync_id = ?
			ORDER BY seq DESC LIMIT 1`, userID, entityType, syncID).Scan(
			&row.Seq, &row.Scope, &row.ScopeKey, &ledger, &row.UserID, &row.EntityType,
			&row.EntitySyncID, &row.Action, &payload, &updated, &device, &actor)
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT seq, scope, scope_key, ledger_id, user_id, entity_type,
				entity_sync_id, action, payload, updated_at, updated_by_device_id, updated_by_user_id
			FROM change_log
			WHERE ledger_id = ? AND entity_type = ? AND entity_sync_id = ?
			ORDER BY seq DESC LIMIT 1`, ledgerID, entityType, syncID).Scan(
			&row.Seq, &row.Scope, &row.ScopeKey, &ledger, &row.UserID, &row.EntityType,
			&row.EntitySyncID, &row.Action, &payload, &updated, &device, &actor)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读实体最新变更：%w", err)
	}
	if ledger.Valid {
		v := ledger.String
		row.LedgerID = &v
	}
	if device.Valid {
		v := device.String
		row.UpdatedByDeviceID = &v
	}
	if actor.Valid {
		v := actor.String
		row.UpdatedByUserID = &v
	}
	row.Payload = []byte(payload)
	t, err := parseStoredTime(updated)
	if err != nil {
		return nil, fmt.Errorf("解析变更时间 %q：%w", updated, err)
	}
	row.UpdatedAt = t
	return &row, nil
}

func decodePayload(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	// 保留 json.Number：pyjson 按 json.loads→dumps 规范化，整数/浮点字面量不丢类型。
	return out, nil
}

func encodePayload(payload map[string]any) ([]byte, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	b, err := pyjson.Dumps(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
	}
	return b, nil
}
