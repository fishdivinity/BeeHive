package mcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// Non-rule workflow state is working data with a bounded useful life. Exports,
// import plans, previews, checkpoints and review items are kept per kind with a
// TTL and per-user row/byte budgets. Rule kinds (recurring_rule and
// classification_rule) are durable configuration and are intentionally absent
// from this table, as are unknown kinds from newer writers.
//
// Budgets are per user and per kind: a single user cannot pin unbounded history
// through repeated previews or exports. In-progress rows (executing/running) are
// never evicted, even when that leaves a user temporarily above budget.
//
// Retention rationale: exported CSV snapshots and classification previews are
// short-lived hand-off artifacts (24h); import plans are larger and may need a
// few days of retry/review (7d); reconciliation checkpoints and review items are
// user-facing reference data kept for half a year. Row limits bound record count;
// byte limits are sized for the largest supported plan (200 candidates) with
// headroom for normalized payloads, while a per-record limit rejects pathological
// single writes before they reach SQLite.
const (
	mcpExportTTL                  = 24 * time.Hour
	mcpExportMaxRowsPerUser       = 20
	mcpExportMaxBytesPerUser      = int64(256 << 20)
	mcpExportMaxRowsGlobal        = 1000
	mcpExportMaxBytesGlobal       = int64(2 << 30)
	mcpExportMaxFileBytes         = int64(64 << 20)
	mcpExportStageTTL             = time.Hour
	mcpExportSingleRecordMaxBytes = int64(1 << 20)
)

type stateRetentionPolicy struct {
	TTL            time.Duration
	MaxRows        int
	MaxBytes       int64
	MaxRecordBytes int64
}

var stateRetentionPolicies = map[string]stateRetentionPolicy{
	"export": {
		TTL: mcpExportTTL, MaxRows: mcpExportMaxRowsPerUser, MaxBytes: mcpExportMaxBytesPerUser,
		MaxRecordBytes: mcpExportSingleRecordMaxBytes,
	},
	"import_plan": {
		TTL: 7 * 24 * time.Hour, MaxRows: 100, MaxBytes: 32 << 20, MaxRecordBytes: 8 << 20,
	},
	"classification_preview": {
		TTL: 24 * time.Hour, MaxRows: 50, MaxBytes: 16 << 20, MaxRecordBytes: 8 << 20,
	},
	"checkpoint": {
		TTL: 180 * 24 * time.Hour, MaxRows: 100, MaxBytes: 16 << 20, MaxRecordBytes: 2 << 20,
	},
	"review_item": {
		TTL: 180 * 24 * time.Hour, MaxRows: 500, MaxBytes: 16 << 20, MaxRecordBytes: 2 << 20,
	},
}

// stateRecordSizeSQL counts stored payload bytes. Export records keep only small
// metadata in data_json but are accounted by the CSV file size they own, while
// legacy export rows still count their inline CSV so cleanup drains them first.
const stateRecordSizeSQL = `CASE
	WHEN kind = 'export' AND json_valid(data_json)
		THEN COALESCE(json_extract(data_json, '$.file_bytes'), length(CAST(data_json AS BLOB)))
	ELSE length(CAST(data_json AS BLOB))
END`

func stateRetentionPolicyFor(kind string) (stateRetentionPolicy, bool) {
	policy, ok := stateRetentionPolicies[kind]
	return policy, ok
}

func stateRecordProtectedStatus(status string) bool {
	return status == "executing" || status == "running"
}

func stateBytesLabel(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<20:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

type stateTrimResult struct {
	deleted int64
	bytes   int64
	ids     []string
}

// maxWorkflowAuditDataBytes bounds what workflow saves copy into audit_logs.
// Audit rows are retained independently of mcp_state_records, so a large
// import plan or preview must not be duplicated there in full.
const maxWorkflowAuditDataBytes = 64 << 10

func workflowAuditRecord(row *store.MCPStateRecord) map[string]any {
	if len(row.DataJSON) <= maxWorkflowAuditDataBytes {
		return recordOut(row, true)
	}
	out := recordOut(row, false)
	out["data_truncated"] = true
	out["data_bytes"] = len(row.DataJSON)
	return out
}

// trimStateKindTx removes expired rows and, when a budget is exceeded, the
// oldest deletable rows for one kind/user until the projection fits. replace*
// describes the old version of keepID (identical to add* for a plain update);
// add* describes the record about to be inserted or the updated payload. With
// strict=true an over-budget projection is an error so the caller's transaction
// rolls back instead of silently accepting a new write above quota.
func trimStateKindTx(ctx context.Context, tx *sql.Tx, userID, kind string, policy stateRetentionPolicy,
	now time.Time, keepID string, replaceCount int, replaceBytes int64, addCount int, addBytes int64, strict bool) (stateTrimResult, error) {
	var res stateTrimResult
	rows, err := tx.QueryContext(ctx, `SELECT id, status, updated_at, `+stateRecordSizeSQL+`
		FROM mcp_state_records WHERE user_id = ? AND kind = ?
		ORDER BY updated_at ASC, rowid ASC`, userID, kind)
	if err != nil {
		return res, err
	}
	type candidate struct {
		id, status, updated string
		size                int64
	}
	candidates := make([]candidate, 0)
	var currentCount, currentBytes int64
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.status, &c.updated, &c.size); err != nil {
			_ = rows.Close()
			return res, err
		}
		candidates = append(candidates, c)
		currentCount++
		currentBytes += c.size
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return res, err
	}
	_ = rows.Close()

	projectedCount := currentCount - int64(replaceCount) + int64(addCount)
	projectedBytes := currentBytes - replaceBytes + addBytes
	cutoff := ""
	if policy.TTL > 0 {
		cutoff = store.FormatTime(now.Add(-policy.TTL))
	}
	for _, c := range candidates {
		if c.id == keepID || stateRecordProtectedStatus(c.status) {
			continue
		}
		expired := cutoff != "" && c.updated < cutoff
		over := (policy.MaxRows > 0 && projectedCount > int64(policy.MaxRows)) ||
			(policy.MaxBytes > 0 && projectedBytes > policy.MaxBytes)
		if !expired && !over {
			continue
		}
		result, err := tx.ExecContext(ctx,
			`DELETE FROM mcp_state_records WHERE id = ? AND user_id = ? AND kind = ?`, c.id, userID, kind)
		if err != nil {
			return res, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			continue
		}
		projectedCount--
		projectedBytes -= c.size
		res.deleted++
		res.bytes += c.size
		res.ids = append(res.ids, c.id)
	}
	if strict && ((policy.MaxRows > 0 && projectedCount > int64(policy.MaxRows)) ||
		(policy.MaxBytes > 0 && projectedBytes > policy.MaxBytes)) {
		return res, ValueError("%s state limit exceeded: at most %d records and %s per user; older records are retained while an operation is in progress",
			kind, policy.MaxRows, stateBytesLabel(policy.MaxBytes))
	}
	return res, nil
}

// StatePruneResult reports what one retention pass removed.
type StatePruneResult struct {
	Records int64
	Bytes   int64
	Files   int64
}

func stateKindUsers(ctx context.Context, q *sql.DB, kind string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT user_id FROM mcp_state_records WHERE kind = ? ORDER BY user_id`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := make([]string, 0)
	for rows.Next() {
		var userID string
		if err := rows.Scan(&userID); err != nil {
			return nil, err
		}
		users = append(users, userID)
	}
	return users, rows.Err()
}

// pruneMCPState applies every non-rule retention policy and sweeps expired
// export files. Database rows are removed in short write transactions and file
// deletion happens only after commit, so a failed delete leaves an orphan for
// the next sweep rather than a dangling state record.
func pruneMCPState(ctx context.Context, st *store.Store, now time.Time) (StatePruneResult, error) {
	var result StatePruneResult
	if st == nil {
		return result, nil
	}
	root, rootErr := exportStorageRoot(ctx, st.ReadDB())
	kinds := make([]string, 0, len(stateRetentionPolicies))
	for kind := range stateRetentionPolicies {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		policy := stateRetentionPolicies[kind]
		users, err := stateKindUsers(ctx, st.ReadDB(), kind)
		if err != nil {
			return result, err
		}
		for _, userID := range users {
			var removed []string
			err := st.WithTx(ctx, func(tx *sql.Tx) error {
				trim, trimErr := trimStateKindTx(ctx, tx, userID, kind, policy, now, "", 0, 0, 0, 0, false)
				if trimErr != nil {
					return trimErr
				}
				result.Records += trim.deleted
				result.Bytes += trim.bytes
				if kind == "export" {
					removed = append(removed, trim.ids...)
				}
				return nil
			})
			if err != nil {
				return result, err
			}
			if kind == "export" && rootErr == nil {
				for _, id := range removed {
					ok, removeErr := removeExportFile(root, id)
					if removeErr != nil {
						return result, removeErr
					}
					if ok {
						result.Files++
					}
				}
			}
		}
	}
	if rootErr != nil {
		return result, rootErr
	}
	swept, err := sweepExportOrphans(root, now)
	result.Files += swept
	if err != nil {
		return result, err
	}
	return result, nil
}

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
	if err := pyjson.DecodeUseNumber([]byte(raw), &out); err != nil {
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
	dataJSON := encodeJSON(opts.data)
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
			before = workflowAuditRecord(existing)
			if opts.kind == "import_plan" && (existing.UserID != userID || existing.Status == "executing" || existing.Status == "completed" || existing.Status == "undone") {
				return ValueError("An executing/completed import plan cannot be edited; create a new preview")
			}
			if opts.kind == "recurring_rule" && existing.Status == "executing" {
				return ValueError("REVISION_CONFLICT: workflow record changed")
			}
			if policy, ok := stateRetentionPolicyFor(opts.kind); ok {
				if policy.MaxRecordBytes > 0 && int64(len(dataJSON)) > policy.MaxRecordBytes {
					return ValueError("%s record is too large: %d bytes (maximum %s)",
						opts.kind, len(dataJSON), stateBytesLabel(policy.MaxRecordBytes))
				}
				if _, err := trimStateKindTx(ctx, tx, userID, opts.kind, policy, now, existing.ID,
					1, int64(len(existing.DataJSON)), 1, int64(len(dataJSON)), true); err != nil {
					return err
				}
			}
			updated := *existing
			updated.Status = status
			updated.DataJSON = dataJSON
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
			if policy, ok := stateRetentionPolicyFor(opts.kind); ok {
				if policy.MaxRecordBytes > 0 && int64(len(dataJSON)) > policy.MaxRecordBytes {
					return ValueError("%s record is too large: %d bytes (maximum %s)",
						opts.kind, len(dataJSON), stateBytesLabel(policy.MaxRecordBytes))
				}
				if _, err := trimStateKindTx(ctx, tx, userID, opts.kind, policy, now, id,
					0, 0, 1, int64(len(dataJSON)), true); err != nil {
					return err
				}
			}
			row = &store.MCPStateRecord{
				ID: id, UserID: userID, LedgerID: ledger.ID, Kind: opts.kind, Revision: 1,
				Status: status, DataJSON: dataJSON, NextDueAt: opts.nextDueAt,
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
		auditAfter := any(result)
		if len(row.DataJSON) > maxWorkflowAuditDataBytes {
			compact := maps.Clone(result)
			compact["data"] = nil
			compact["data_truncated"] = true
			compact["data_bytes"] = len(row.DataJSON)
			auditAfter = compact
		}
		meta := map[string]any{"record_id": row.ID, "before": before, "after": auditAfter}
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
