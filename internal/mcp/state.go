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

// 非规则类工作流状态是有效期有界的运行数据。导出、
// 导入计划、预览、检查点和核对项按 kind 分别保存，各自有
// TTL 以及每用户的行数/字节预算。规则类 kind（recurring_rule 与
// classification_rule）是持久配置，有意不放入本表；
// 来自更新版本写入方的未知 kind 同样不在表中。
//
// 预算按用户和 kind 分别计算：单个用户不能通过反复预览或导出
// 长期占住无界的历史数据。进行中的行（executing/running）
// 永远不会被淘汰，即使这会让该用户暂时超出预算。
//
// 保留期依据：导出的 CSV 快照和分类预览是短期中间产物（24h）；
// 导入计划更大，可能需要几天的重试/核对时间（7d）；
// 对账检查点和核对项是面向用户的参考数据，保留半年。
// 行数上限约束记录数量；字节上限按支持的最大计划（200 个候选）
// 并给归一化后的 payload 预留余量，而单条记录上限会在异常的
// 单条写入到达 SQLite 之前将其拒绝，避免其
// 写入数据库。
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

// stateRecordSizeSQL 统计存储的 payload 字节数。导出记录在 data_json 中
// 只保留少量元数据，但按它拥有的 CSV 文件大小计账；没有 file_bytes 的内联
// CSV 行仍按 data_json 字节数计数，因此清理时会优先排空它们。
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

// maxWorkflowAuditDataBytes 限定工作流保存时复制进 audit_logs 的数据大小。
// 审计行独立于 mcp_state_records 保留，因此大的导入计划或预览
// 不能完整地再复制一份到审计日志。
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

// trimStateKindTx 删除过期行，并在超出预算时删除同一 kind/用户下
// 最旧的可删行，直到投影回到预算内。replace* 描述 keepID 的旧版本
// （普通更新时与 add* 相同）；add* 描述即将插入的记录或更新后的
// payload。strict=true 时，超出预算的投影视为错误，
// 让调用方的事务回滚，而不是静默接受一次
// 超过配额的新写入。
func trimStateKindTx(ctx context.Context, tx *sql.Tx, userID, kind string, policy stateRetentionPolicy,
	now time.Time, keepID string, replaceCount int, replaceBytes int64, addCount int, addBytes int64, strict bool,
) (stateTrimResult, error) {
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

// StatePruneResult 报告一次保留期清理删除了什么。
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
	defer func() { _ = rows.Close() }()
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

// pruneMCPState 执行全部非规则类保留策略，并清扫过期的
// 导出文件。数据库行在短的写事务中删除，文件删除只在
// 事务提交后进行，因此删除失败会留下一个孤儿文件
// 等待下一轮清扫，而不是留下悬空的状态记录。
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
