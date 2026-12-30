package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MCPWriteOperation 是 mcp_write_operations 的一行。
// PlanJSON/ResultsJSON/ErrorJSON 保留落库原文；解析与安全错误对象由 MCP 层负责。
type MCPWriteOperation struct {
	ID          string
	UserID      string
	LedgerID    string
	RequestKey  string
	RequestHash string
	Kind        string
	Status      string
	PlanJSON    string
	ResultsJSON string
	ErrorJSON   *string
	LeaseID     *string
	LeaseUntil  *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// MCPStateRecord 是 mcp_state_records 的一行（版本化工作流数据）。
type MCPStateRecord struct {
	ID        string
	UserID    string
	LedgerID  string
	Kind      string
	Revision  int64
	Status    string
	DataJSON  string
	NextDueAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// MCPSourceReference 是 mcp_source_references 的一行（交易的外部来源标识）。
type MCPSourceReference struct {
	ID              string
	LedgerID        string
	TxSyncID        string
	SourceSystem    string
	SourceID        string
	MetadataJSON    string
	CreatedByUserID string
	CreatedAt       time.Time
}

// MCPCallLogRecord 是一次 MCP tool 调用审计（写入 mcp_call_logs，读取由 profile 域负责）。
type MCPCallLogRecord struct {
	UserID       string
	PATID        *string
	PATPrefix    *string
	PATName      *string
	ToolName     string
	Status       string
	ErrorMessage *string
	ArgsSummary  *string
	DurationMS   int64
	ClientIP     *string
	CalledAt     time.Time
}

const mcpWriteOperationColumns = `id, user_id, ledger_id, request_key, request_hash, kind,
	status, plan_json, results_json, error_json, lease_id, lease_until, created_at, updated_at`

func scanMCPWriteOperation(row rowScanner) (*MCPWriteOperation, error) {
	var (
		op               MCPWriteOperation
		errJSON, leaseID sql.NullString
		leaseUntil       sql.NullString
		created, updated string
	)
	err := row.Scan(&op.ID, &op.UserID, &op.LedgerID, &op.RequestKey, &op.RequestHash,
		&op.Kind, &op.Status, &op.PlanJSON, &op.ResultsJSON, &errJSON, &leaseID,
		&leaseUntil, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读 MCP operation：%w", err)
	}
	op.ErrorJSON = ptrFromNull(errJSON)
	op.LeaseID = ptrFromNull(leaseID)
	if op.LeaseUntil, err = parseNullableTime(leaseUntil); err != nil {
		return nil, fmt.Errorf("解析 MCP operation 租约时间：%w", err)
	}
	if op.CreatedAt, err = ParseTime(created); err != nil {
		return nil, fmt.Errorf("解析 MCP operation 创建时间：%w", err)
	}
	if op.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, fmt.Errorf("解析 MCP operation 更新时间：%w", err)
	}
	return &op, nil
}

// InsertMCPWriteOperationTx 在调用方事务里插入一条 operation。
// 唯一键 (user_id, request_key) 冲突时返回底层约束错误，供幂等重放路径识别。
func InsertMCPWriteOperationTx(ctx context.Context, tx *sql.Tx, op *MCPWriteOperation) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_write_operations(`+mcpWriteOperationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		op.ID, op.UserID, op.LedgerID, op.RequestKey, op.RequestHash, op.Kind, op.Status,
		op.PlanJSON, op.ResultsJSON, nullableText(op.ErrorJSON), nullableText(op.LeaseID),
		nullableTime(op.LeaseUntil), textTime(op.CreatedAt), textTime(op.UpdatedAt)); err != nil {
		return fmt.Errorf("写入 MCP operation：%w", err)
	}
	return nil
}

// InsertMCPWriteOperationIfAbsentTx 在同一事务里按 (user_id, request_key) 幂等插入。
// 已存在时不覆盖原行，返回原 operation 供调用方比较 request_hash 或重放。
func InsertMCPWriteOperationIfAbsentTx(ctx context.Context, tx *sql.Tx, op *MCPWriteOperation) (*MCPWriteOperation, bool, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO mcp_write_operations(`+mcpWriteOperationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, request_key) DO NOTHING`,
		op.ID, op.UserID, op.LedgerID, op.RequestKey, op.RequestHash, op.Kind, op.Status,
		op.PlanJSON, op.ResultsJSON, nullableText(op.ErrorJSON), nullableText(op.LeaseID),
		nullableTime(op.LeaseUntil), textTime(op.CreatedAt), textTime(op.UpdatedAt))
	if err != nil {
		return nil, false, fmt.Errorf("幂等写入 MCP operation：%w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return op, true, nil
	}
	existing, err := scanMCPWriteOperation(tx.QueryRowContext(ctx,
		`SELECT `+mcpWriteOperationColumns+` FROM mcp_write_operations
		WHERE user_id = ? AND request_key = ?`, op.UserID, op.RequestKey))
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

// GetMCPWriteOperation 按 id 读取 operation；不存在返回 (nil, nil)。
func (s *Store) GetMCPWriteOperation(ctx context.Context, id string) (*MCPWriteOperation, error) {
	return scanMCPWriteOperation(s.ReadDB().QueryRowContext(ctx,
		`SELECT `+mcpWriteOperationColumns+` FROM mcp_write_operations WHERE id = ?`, id))
}

// GetMCPWriteOperationByKey 按 (user_id, request_key) 读取 operation；不存在返回 (nil, nil)。
func (s *Store) GetMCPWriteOperationByKey(ctx context.Context, userID, requestKey string) (*MCPWriteOperation, error) {
	return scanMCPWriteOperation(s.ReadDB().QueryRowContext(ctx,
		`SELECT `+mcpWriteOperationColumns+` FROM mcp_write_operations
		WHERE user_id = ? AND request_key = ?`, userID, requestKey))
}

// ListMCPWriteOperations 按创建时间倒序列出用户在某账本的 operation。
func (s *Store) ListMCPWriteOperations(ctx context.Context, userID, ledgerID string, limit int) ([]MCPWriteOperation, error) {
	rows, err := s.ReadDB().QueryContext(ctx, `SELECT `+mcpWriteOperationColumns+`
		FROM mcp_write_operations WHERE user_id = ? AND ledger_id = ?
		ORDER BY created_at DESC, id DESC LIMIT ?`, userID, ledgerID, limit)
	if err != nil {
		return nil, fmt.Errorf("列 MCP operation：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]MCPWriteOperation, 0)
	for rows.Next() {
		op, err := scanMCPWriteOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *op)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读 MCP operation 列表：%w", err)
	}
	return out, nil
}

// UpdateMCPWriteOperationCASTx 更新可变字段（status/results/error/lease/updated_at），
// 条件为 id + expectedStatus + expectedLeaseID（nil 表示要求租约列为 NULL）。
// 返回 false 表示期间被其他写者改动（或行不存在）。
func UpdateMCPWriteOperationCASTx(ctx context.Context, tx *sql.Tx, op *MCPWriteOperation, expectedStatus string, expectedLeaseID *string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE mcp_write_operations
		SET status = ?, results_json = ?, error_json = ?, lease_id = ?, lease_until = ?, updated_at = ?
		WHERE id = ? AND status = ? AND lease_id IS ?`,
		op.Status, op.ResultsJSON, nullableText(op.ErrorJSON), nullableText(op.LeaseID),
		nullableTime(op.LeaseUntil), textTime(op.UpdatedAt), op.ID, expectedStatus,
		nullableText(expectedLeaseID))
	if err != nil {
		return false, fmt.Errorf("更新 MCP operation：%w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	op.CreatedAt = op.CreatedAt.UTC()
	return true, nil
}

// AcquireMCPWriteOperationLeaseTx 在事务内抢占 operation 租约：
// 仅未完成、且无租约、租约已过期或租约属于同一 leaseID 时成功（failed/partial 可续跑）。
func AcquireMCPWriteOperationLeaseTx(ctx context.Context, tx *sql.Tx, id, leaseID string, leaseUntil, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE mcp_write_operations
		SET lease_id = ?, lease_until = ?, updated_at = ?
		WHERE id = ? AND status != 'completed'
		  AND (lease_id IS NULL OR lease_until IS NULL OR lease_until <= ? OR lease_id = ?)`,
		leaseID, textTime(leaseUntil), textTime(now), id, textTime(now), leaseID)
	if err != nil {
		return false, fmt.Errorf("抢占 MCP operation 租约：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReleaseMCPWriteOperationLeaseTx 仅当租约仍属于 leaseID 时清空租约。
func ReleaseMCPWriteOperationLeaseTx(ctx context.Context, tx *sql.Tx, id, leaseID string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE mcp_write_operations
		SET lease_id = NULL, lease_until = NULL, updated_at = ? WHERE id = ? AND lease_id = ?`,
		textTime(now), id, leaseID)
	if err != nil {
		return false, fmt.Errorf("释放 MCP operation 租约：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

const mcpStateRecordColumns = `id, user_id, ledger_id, kind, revision, status,
	data_json, next_due_at, created_at, updated_at`

func scanMCPStateRecord(row rowScanner) (*MCPStateRecord, error) {
	var (
		rec              MCPStateRecord
		nextDue          sql.NullString
		created, updated string
	)
	err := row.Scan(&rec.ID, &rec.UserID, &rec.LedgerID, &rec.Kind, &rec.Revision,
		&rec.Status, &rec.DataJSON, &nextDue, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读 MCP 状态记录：%w", err)
	}
	if rec.NextDueAt, err = parseNullableTime(nextDue); err != nil {
		return nil, fmt.Errorf("解析 MCP 状态 next_due_at：%w", err)
	}
	if rec.CreatedAt, err = ParseTime(created); err != nil {
		return nil, fmt.Errorf("解析 MCP 状态创建时间：%w", err)
	}
	if rec.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, fmt.Errorf("解析 MCP 状态更新时间：%w", err)
	}
	return &rec, nil
}

// InsertMCPStateRecordTx 在调用方事务里插入状态记录；revision 必须 ≥ 1。
func InsertMCPStateRecordTx(ctx context.Context, tx *sql.Tx, rec *MCPStateRecord) error {
	if rec.Revision <= 0 {
		rec.Revision = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_state_records(`+mcpStateRecordColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.UserID, rec.LedgerID, rec.Kind, rec.Revision, rec.Status, rec.DataJSON,
		nullableTime(rec.NextDueAt), textTime(rec.CreatedAt), textTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("写入 MCP 状态记录：%w", err)
	}
	return nil
}

// GetMCPStateRecord 按 id 读取；不存在返回 (nil, nil)。
func (s *Store) GetMCPStateRecord(ctx context.Context, id string) (*MCPStateRecord, error) {
	return scanMCPStateRecord(s.ReadDB().QueryRowContext(ctx,
		`SELECT `+mcpStateRecordColumns+` FROM mcp_state_records WHERE id = ?`, id))
}

// UpdateMCPStateRecordCAS 以 revision 做乐观锁更新 status/data_json/next_due_at/updated_at，
// 同时把 revision 置为 expectedRevision+1。返回 false 表示版本冲突或不属于该用户。
// 成功后写回 rec.Revision。
func UpdateMCPStateRecordCAS(ctx context.Context, tx *sql.Tx, rec *MCPStateRecord, expectedRevision int64) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE mcp_state_records
		SET revision = ?, status = ?, data_json = ?, next_due_at = ?, updated_at = ?
		WHERE id = ? AND user_id = ? AND revision = ?`,
		expectedRevision+1, rec.Status, rec.DataJSON, nullableTime(rec.NextDueAt),
		textTime(rec.UpdatedAt), rec.ID, rec.UserID, expectedRevision)
	if err != nil {
		return false, fmt.Errorf("更新 MCP 状态记录：%w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	rec.Revision = expectedRevision + 1
	return true, nil
}

// DeleteMCPStateRecordTx 物理删除状态记录（仅限属于该用户的记录）。
func DeleteMCPStateRecordTx(ctx context.Context, tx *sql.Tx, userID, id string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM mcp_state_records WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return false, fmt.Errorf("删除 MCP 状态记录：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MCPStateRecordFilter 是状态记录列表查询条件（user+ledger+kind 必填；status 可选）。
type MCPStateRecordFilter struct {
	UserID   string
	LedgerID string
	Kind     string
	Status   *string
	Limit    int
	Offset   int
}

// ListMCPStateRecords 返回分页列表（created_at DESC, id DESC）与满足条件的总数。
func (s *Store) ListMCPStateRecords(ctx context.Context, f MCPStateRecordFilter) ([]MCPStateRecord, int, error) {
	where := ` WHERE user_id = ? AND ledger_id = ? AND kind = ?`
	args := []any{f.UserID, f.LedgerID, f.Kind}
	if f.Status != nil {
		where += ` AND status = ?`
		args = append(args, *f.Status)
	}
	var total int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_state_records`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("统计 MCP 状态记录：%w", err)
	}
	query := `SELECT ` + mcpStateRecordColumns + ` FROM mcp_state_records` + where +
		` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), f.Limit, f.Offset)
	rows, err := s.ReadDB().QueryContext(ctx, query, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("列 MCP 状态记录：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]MCPStateRecord, 0)
	for rows.Next() {
		rec, err := scanMCPStateRecord(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("读 MCP 状态记录列表：%w", err)
	}
	return out, total, nil
}

// ListDueMCPStateRecords 返回 kind 匹配、status 属于给定集合、next_due_at 非空且 ≤ dueBefore 的记录，
// 按 next_due_at 升序（调度器每轮最多取 limit 条）。
func (s *Store) ListDueMCPStateRecords(ctx context.Context, kind string, statuses []string, dueBefore time.Time, limit int) ([]MCPStateRecord, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	var query strings.Builder
	query.WriteString(`SELECT ` + mcpStateRecordColumns + ` FROM mcp_state_records
		WHERE kind = ? AND next_due_at IS NOT NULL AND next_due_at <= ? AND status IN (`)
	args := []any{kind, textTime(dueBefore)}
	for i, status := range statuses {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString("?")
		args = append(args, status)
	}
	query.WriteString(`) ORDER BY next_due_at ASC, id ASC LIMIT ?`)
	args = append(args, limit)
	rows, err := s.ReadDB().QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("列到期 MCP 状态记录：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]MCPStateRecord, 0)
	for rows.Next() {
		rec, err := scanMCPStateRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读到期 MCP 状态记录：%w", err)
	}
	return out, nil
}

const mcpSourceReferenceColumns = `id, ledger_id, tx_sync_id, source_system, source_id,
	metadata_json, created_by_user_id, created_at`

func scanMCPSourceReference(row rowScanner) (*MCPSourceReference, error) {
	var (
		ref     MCPSourceReference
		created string
	)
	err := row.Scan(&ref.ID, &ref.LedgerID, &ref.TxSyncID, &ref.SourceSystem, &ref.SourceID,
		&ref.MetadataJSON, &ref.CreatedByUserID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读 MCP 来源引用：%w", err)
	}
	if ref.CreatedAt, err = ParseTime(created); err != nil {
		return nil, fmt.Errorf("解析 MCP 来源引用创建时间：%w", err)
	}
	return &ref, nil
}

// InsertMCPSourceReferenceTx 插入来源引用；唯一键 (ledger_id, source_system, source_id)
// 冲突时返回底层约束错误，供预留/关联路径处理竞争。
func InsertMCPSourceReferenceTx(ctx context.Context, tx *sql.Tx, ref *MCPSourceReference) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_source_references(`+mcpSourceReferenceColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ref.ID, ref.LedgerID, ref.TxSyncID, ref.SourceSystem, ref.SourceID,
		ref.MetadataJSON, ref.CreatedByUserID, textTime(ref.CreatedAt))
	if err != nil {
		return fmt.Errorf("写入 MCP 来源引用：%w", err)
	}
	return nil
}

// GetMCPSourceReference 按 id 读取；不存在返回 (nil, nil)。
func (s *Store) GetMCPSourceReference(ctx context.Context, id string) (*MCPSourceReference, error) {
	return scanMCPSourceReference(s.ReadDB().QueryRowContext(ctx,
		`SELECT `+mcpSourceReferenceColumns+` FROM mcp_source_references WHERE id = ?`, id))
}

// FindMCPSourceReferenceBySource 按唯一来源标识读取；不存在返回 (nil, nil)。
func (s *Store) FindMCPSourceReferenceBySource(ctx context.Context, ledgerID, sourceSystem, sourceID string) (*MCPSourceReference, error) {
	return scanMCPSourceReference(s.ReadDB().QueryRowContext(ctx,
		`SELECT `+mcpSourceReferenceColumns+` FROM mcp_source_references
		WHERE ledger_id = ? AND source_system = ? AND source_id = ?`, ledgerID, sourceSystem, sourceID))
}

// ListMCPSourceReferencesByTx 返回某交易的全部来源引用，按创建时间升序。
func (s *Store) ListMCPSourceReferencesByTx(ctx context.Context, ledgerID, txSyncID string) ([]MCPSourceReference, error) {
	rows, err := s.ReadDB().QueryContext(ctx, `SELECT `+mcpSourceReferenceColumns+`
		FROM mcp_source_references WHERE ledger_id = ? AND tx_sync_id = ?
		ORDER BY created_at ASC, id ASC`, ledgerID, txSyncID)
	if err != nil {
		return nil, fmt.Errorf("列交易 MCP 来源引用：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]MCPSourceReference, 0)
	for rows.Next() {
		ref, err := scanMCPSourceReference(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读交易 MCP 来源引用：%w", err)
	}
	return out, nil
}

// DeleteMCPSourceReferenceTx 按 id + ledger_id 物理删除来源引用。
func DeleteMCPSourceReferenceTx(ctx context.Context, tx *sql.Tx, ledgerID, id string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM mcp_source_references WHERE id = ? AND ledger_id = ?`, id, ledgerID)
	if err != nil {
		return false, fmt.Errorf("删除 MCP 来源引用：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// InsertMCPCallLog 写一条 MCP 调用审计；失败由调用方决定是否忽略（不得影响 tool 结果）。
func (s *Store) InsertMCPCallLog(ctx context.Context, row MCPCallLogRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO mcp_call_logs(
		user_id, pat_id, pat_prefix, pat_name, tool_name, status, error_message,
		args_summary, duration_ms, client_ip, called_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.UserID, nullableText(row.PATID), nullableText(row.PATPrefix), nullableText(row.PATName),
		row.ToolName, row.Status, nullableText(row.ErrorMessage), nullableText(row.ArgsSummary),
		row.DurationMS, nullableText(row.ClientIP), textTime(row.CalledAt))
	if err != nil {
		return fmt.Errorf("写入 MCP 调用审计：%w", err)
	}
	return nil
}

// PruneMCPCallLogs 删除 called_at 严格早于 cutoff 的调用审计，返回删除行数。
func (s *Store) PruneMCPCallLogs(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mcp_call_logs WHERE called_at < ?`, textTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("清理 MCP 调用审计：%w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
