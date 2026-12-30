package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/fishdivinity/beehive/internal/store"
)

// Pull 按游标增量返回调用方可访问的变更、账本信息与冲突样本。
func (e *Engine) Pull(ctx context.Context, req PullRequest) (*PullResponse, error) {
	limit := req.Limit
	if limit == 0 {
		limit = DefaultPullLimit
	}
	if limit < 1 || limit > MaxPullLimit {
		return nil, fmt.Errorf("%w: %d", ErrInvalidLimit, limit)
	}
	if req.Since < 0 {
		return nil, fmt.Errorf("%w: since 不能为负", ErrInvalidRequest)
	}
	if req.DeviceID != nil && req.RestoreDeviceID != nil {
		return nil, ErrDeviceConflict
	}
	deviceID := ""
	if req.DeviceID != nil {
		deviceID = *req.DeviceID
	}
	if req.RestoreDeviceID != nil {
		deviceID = *req.RestoreDeviceID
	}
	restoring := req.Since == 0 || req.RestoreDeviceID != nil

	now := e.now()
	resp := &PullResponse{Changes: make([]ChangeDTO, 0)}
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		if deviceID != "" {
			if err := validateDeviceTx(ctx, tx, req.UserID, deviceID, now); err != nil {
				return err
			}
		}
		if req.PreTx != nil {
			if err := req.PreTx(ctx, tx); err != nil {
				return err
			}
		}
		access, err := e.access.LedgersForUserTx(ctx, tx, req.UserID)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(access))
		for _, lg := range access {
			ids = append(ids, lg.ID)
		}
		query := `SELECT c.seq, c.scope, c.scope_key, c.ledger_id, c.user_id, c.entity_type,
				c.entity_sync_id, c.action, c.payload, c.updated_at, c.updated_by_device_id,
				l.external_id
			FROM change_log c LEFT JOIN ledgers l ON l.id = c.ledger_id
			WHERE c.seq > ? AND (`
		args := []any{req.Since}
		clauses := make([]string, 0, 2)
		if len(ids) > 0 {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
			clauses = append(clauses, `(c.scope = 'ledger' AND c.ledger_id IN (`+placeholders+`))`)
			for _, id := range ids {
				args = append(args, id)
			}
		}
		clauses = append(clauses, `(c.scope = 'user' AND c.user_id = ?)`)
		args = append(args, req.UserID)
		query += strings.Join(clauses, " OR ") + `)`
		if deviceID != "" && !restoring {
			// 上游用 is_distinct_from：NULL 设备（服务端 restore）必须对每台设备可见。
			query += ` AND c.updated_by_device_id IS NOT ?`
			args = append(args, deviceID)
		}
		query += ` ORDER BY c.seq ASC LIMIT ?`
		args = append(args, limit+1)

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("拉取变更：%w", err)
		}
		type rawRow struct {
			seq                                       int64
			scope, scopeKey, entityType, entitySyncID string
			action, payload, updatedAt, userID        string
			device                                    sql.NullString
			ledgerID, externalID                      sql.NullString
		}
		var collected []rawRow
		for rows.Next() {
			var r rawRow
			if err := rows.Scan(
				&r.seq, &r.scope, &r.scopeKey, &r.ledgerID, &r.userID, &r.entityType,
				&r.entitySyncID, &r.action, &r.payload, &r.updatedAt, &r.device, &r.externalID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描变更：%w", err)
			}
			collected = append(collected, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		hasMore := len(collected) > limit
		if hasMore {
			collected = collected[:limit]
		}
		resp.HasMore = hasMore
		resp.ServerCursor = req.Since
		perLedger := map[string]int64{}
		for _, r := range collected {
			outLedger := ""
			if r.scope == ScopeUser {
				outLedger = UserGlobalSentinel
			} else if r.externalID.Valid {
				outLedger = r.externalID.String
			}
			if r.seq > resp.ServerCursor {
				resp.ServerCursor = r.seq
			}
			if r.seq > perLedger[outLedger] {
				perLedger[outLedger] = r.seq
			}
			payload, err := e.decodePayload([]byte(r.payload))
			if err != nil {
				return err
			}
			if r.entityType == "transaction" && r.scope == ScopeLedger && r.ledgerID.Valid {
				if err := enrichTransactionActor(ctx, tx, r.ledgerID.String, r.entitySyncID, payload); err != nil {
					return err
				}
			}
			updated, err := parseStoredTime(r.updatedAt)
			if err != nil {
				return fmt.Errorf("解析变更时间：%w", err)
			}
			var device *string
			if r.device.Valid {
				v := r.device.String
				device = &v
			}
			resp.Changes = append(resp.Changes, ChangeDTO{
				ChangeID:          r.seq,
				LedgerID:          outLedger,
				EntityType:        r.entityType,
				EntitySyncID:      r.entitySyncID,
				Action:            r.action,
				Payload:           payload,
				UpdatedAt:         formatTimestamp(updated),
				UpdatedByDeviceID: device,
				Scope:             r.scope,
			})
		}
		if deviceID != "" && len(perLedger) > 0 {
			nowStr := store.FormatTime(now)
			for ledgerExternal, last := range perLedger {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO sync_cursors(user_id, device_id, ledger_external_id, last_cursor, updated_at)
					VALUES (?, ?, ?, ?, ?)
					ON CONFLICT(user_id, device_id, ledger_external_id) DO UPDATE SET
						last_cursor = CASE WHEN excluded.last_cursor > sync_cursors.last_cursor
							THEN excluded.last_cursor ELSE sync_cursors.last_cursor END,
						updated_at = excluded.updated_at`,
					req.UserID, deviceID, ledgerExternal, last, nowStr); err != nil {
					return fmt.Errorf("写 sync_cursors：%w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func enrichTransactionActor(ctx context.Context, tx *sql.Tx, ledgerID, syncID string, payload map[string]any) error {
	if isTruthy(payload["createdByUserId"]) && isTruthy(payload["updatedByUserId"]) {
		return nil
	}
	var created, updated sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT created_by_user_id, last_edited_by_user_id FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`,
		ledgerID, syncID).Scan(&created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("补齐交易身份：%w", err)
	}
	if !isTruthy(payload["createdByUserId"]) && created.Valid && created.String != "" {
		payload["createdByUserId"] = created.String
	}
	if !isTruthy(payload["updatedByUserId"]) && updated.Valid && updated.String != "" {
		payload["updatedByUserId"] = updated.String
	}
	return nil
}
