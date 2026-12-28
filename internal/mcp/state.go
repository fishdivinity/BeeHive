package mcp

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// recordOut 对齐上游 workflow_tools.record_out。
func recordOut(row *store.MCPStateRecord, includeData bool) map[string]any {
	var data any
	if includeData {
		data = decodeJSONObject(row.DataJSON)
	}
	var nextDue any
	if row.NextDueAt != nil {
		nextDue = formatISO(*row.NextDueAt)
	}
	return map[string]any{
		"id":                 row.ID,
		"ledger_internal_id": row.LedgerID,
		"kind":               row.Kind,
		"revision":           row.Revision,
		"status":             row.Status,
		"data":               data,
		"next_due_at":        nextDue,
		"created_at":         formatISO(row.CreatedAt),
		"updated_at":         formatISO(row.UpdatedAt),
	}
}

func decodeJSONObject(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := decodeJSONUseNumber([]byte(raw), &out); err != nil {
		return map[string]any{}
	}
	if out == nil {
		return map[string]any{}
	}
	return out
}

func encodeJSON(value any) string {
	raw, err := pyjson.Dumps(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// loadRecord 对齐上游 workflow_tools.load_record：按 id + 可选 kind 读取，并校验当前成员权限。
func (s *Service) loadRecord(ctx context.Context, q queryer, userID, recordID, kind string, write bool) (*store.MCPStateRecord, *ledgerInfo, error) {
	row, err := s.getStateRecord(ctx, q, recordID)
	if err != nil {
		return nil, nil, err
	}
	if row == nil || (kind != "" && row.Kind != kind) {
		return nil, nil, ValueError("Record not found")
	}
	led, err := s.ledgerByInternalID(ctx, q, row.LedgerID)
	if err != nil {
		return nil, nil, err
	}
	if led == nil {
		return nil, nil, ValueError("Record not found")
	}
	// 调用方必须是该账本当前成员，且角色满足 write 要求。
	visible, err := s.visibleLedgers(ctx, q, userID)
	if err != nil {
		return nil, nil, err
	}
	var found *ledgerInfo
	for i := range visible {
		if visible[i].ID == led.ID {
			found = &visible[i]
			break
		}
	}
	if found == nil {
		return nil, nil, ValueError("Ledger not found")
	}
	if write && found.Role != "owner" && found.Role != "editor" {
		return nil, nil, ValueError("Insufficient ledger role")
	}
	return row, found, nil
}

func (s *Service) getStateRecord(ctx context.Context, q queryer, id string) (*store.MCPStateRecord, error) {
	var (
		rec              store.MCPStateRecord
		nextDue          sql.NullString
		created, updated string
	)
	err := q.QueryRowContext(ctx, `SELECT id, user_id, ledger_id, kind, revision, status, data_json,
		next_due_at, created_at, updated_at FROM mcp_state_records WHERE id = ?`, id).
		Scan(&rec.ID, &rec.UserID, &rec.LedgerID, &rec.Kind, &rec.Revision, &rec.Status, &rec.DataJSON,
			&nextDue, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if nextDue.Valid && nextDue.String != "" {
		parsed, perr := parseStoredTime(nextDue.String)
		if perr != nil {
			return nil, perr
		}
		rec.NextDueAt = &parsed
	}
	rec.CreatedAt, _ = parseStoredTime(created)
	rec.UpdatedAt, _ = parseStoredTime(updated)
	return &rec, nil
}

// ledgerByInternalID 按内部主键读取 live 账本（不经成员过滤，调用方自行判权限）。
func (s *Service) ledgerByInternalID(ctx context.Context, q queryer, id string) (*ledgerInfo, error) {
	var (
		led           ledgerInfo
		name, created string
	)
	err := q.QueryRowContext(ctx, `SELECT id, user_id, external_id, COALESCE(name,''), currency,
		month_start_day, created_at FROM ledgers WHERE id = ?`, id).
		Scan(&led.ID, &led.UserID, &led.ExternalID, &name, &led.Currency, &led.MonthStartDay, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	deleted, err := isLedgerDeleted(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if deleted {
		return nil, nil
	}
	led.Name, err = resolveLedgerName(ctx, q, id, led.ExternalID, name)
	if err != nil {
		return nil, err
	}
	led.CreatedAt, _ = parseStoredTime(created)
	return &led, nil
}

// ledgerRole 返回调用方在账本内的角色（非成员返回空串）。
func (s *Service) ledgerRole(ctx context.Context, q queryer, ledgerID, userID string) (string, error) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM ledger_members WHERE ledger_id = ? AND user_id = ?`, ledgerID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

type saveRecordOptions struct {
	kind             string
	data             map[string]any
	recordID         string
	expectedRevision *int64
	status           string
	nextDueAt        *time.Time
	createID         string
	checkCreate      func(ctx context.Context, tx *sql.Tx) (*store.MCPStateRecord, error)
	afterSave        func(ctx context.Context, tx *sql.Tx, row *store.MCPStateRecord) (map[string]any, error)
}

// saveRecord 对齐上游 workflow_tools.save_record：版本化保存 + 审计。
func (s *Service) saveRecord(ctx context.Context, userID string, ledger *ledgerInfo, opts saveRecordOptions) (map[string]any, error) {
	status := opts.status
	if status == "" {
		status = "open"
	}
	var out map[string]any
	err := s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.requireLedger(ctx, tx, userID, ledger.ExternalID, true, false); err != nil {
			return err
		}
		now := s.nowUTC()
		var before any
		var row *store.MCPStateRecord
		if opts.recordID != "" {
			existing, _, err := s.loadRecord(ctx, tx, userID, opts.recordID, opts.kind, true)
			if err != nil {
				return err
			}
			if existing.LedgerID != ledger.ID || opts.expectedRevision == nil {
				return ValueError("Updates require the matching ledger and expected_revision")
			}
			before = recordOut(existing, true)
			if opts.kind == "import_plan" && (existing.UserID != userID || existing.Status == "executing" || existing.Status == "completed" || existing.Status == "undone") {
				return ValueError("An executing/completed import plan cannot be edited; create a new preview")
			}
			if opts.kind == "recurring_rule" && existing.Status == "executing" {
				return ValueError("REVISION_CONFLICT: workflow record changed")
			}
			updated := *existing
			updated.Status = status
			updated.DataJSON = encodeJSON(opts.data)
			updated.NextDueAt = opts.nextDueAt
			updated.UpdatedAt = now
			ok, err := store.UpdateMCPStateRecordCAS(ctx, tx, &updated, *opts.expectedRevision)
			if err != nil {
				return err
			}
			if !ok {
				return ValueError("REVISION_CONFLICT: workflow record changed")
			}
			row = &updated
		} else {
			if opts.checkCreate != nil {
				existing, err := opts.checkCreate(ctx, tx)
				if err != nil {
					return err
				}
				if existing != nil {
					replay := recordOut(existing, true)
					if opts.afterSave != nil {
						extra, err := opts.afterSave(ctx, tx, existing)
						if err != nil {
							return err
						}
						maps.Copy(replay, extra)
					}
					out = replay
					return nil
				}
			}
			id := opts.createID
			if id == "" {
				id = newUUID()
			}
			row = &store.MCPStateRecord{
				ID: id, UserID: userID, LedgerID: ledger.ID, Kind: opts.kind, Revision: 1,
				Status: status, DataJSON: encodeJSON(opts.data), NextDueAt: opts.nextDueAt,
				CreatedAt: now, UpdatedAt: now,
			}
			if err := store.InsertMCPStateRecordTx(ctx, tx, row); err != nil {
				return err
			}
		}
		result := recordOut(row, true)
		if opts.afterSave != nil {
			extra, err := opts.afterSave(ctx, tx, row)
			if err != nil {
				return err
			}
			maps.Copy(result, extra)
		}
		uid := userID
		lid := ledger.ID
		meta := map[string]any{"record_id": row.ID, "before": before, "after": result}
		if err := store.InsertAuditLogTx(ctx, tx, &uid, &lid, "mcp_workflow_"+opts.kind, meta, now); err != nil {
			return err
		}
		out = result
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
