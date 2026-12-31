package etl

import (
	"fmt"
)

// FieldKind 是列在源/目标之间的语义类型；验证时按语义规范化后比较，
// 拷贝时按同一规则转换（时间统一成 store.FormatTime 的 6 位微秒 UTC 文本）。
type FieldKind int

const (
	// KText 是按原始文本比较的列类型。
	KText FieldKind = iota
	// KInt 是按整数比较的列类型。
	KInt
	// KFloat 是按浮点数比较的列类型。
	KFloat
	// KTime 是按时间比较的列类型。
	KTime
	// KBool 是按布尔值比较的列类型。
	KBool
	// KJSON 是语义为 JSON 且按对象结构比较的列类型。
	KJSON
	// KJSONText 是 Text 列但语义为 JSON（上游按 json.loads 读写）：
	// 读写按 JSON 语义比较，但允许上游兼容的空串（`x or "[]"`），非空必须合法。
	KJSONText
	// KJSONRaw 是必须合法 JSON 但按原始文本逐字比较的列（backup_snapshots.snapshot_json）。
	KJSONRaw
)

func (k FieldKind) validatesJSON() bool {
	return k == KJSON || k == KJSONText || k == KJSONRaw
}

// ColPair 是上游列 → Go 列的映射。
type ColPair struct {
	Source string
	Target string
	Kind   FieldKind
}

// TableSpec 是一张上游表的迁移说明。
type TableSpec struct {
	Source     string
	Target     string
	Pairs      []ColPair
	TargetPK   []string
	SourcePK   []string // 源表分页键；空时由 TargetPK 反查源列名
	Derived    []string // 由 Derive 计算的目标列（不在 Pairs 里）
	Derive     func(row map[string]any) (map[string]any, error)
	Skip       bool
	SkipReason string
}

// deriveChangeLog 把 sync_changes 一行映射成 change_log 行。
//
//   - scope_key：ledger 作用域用 ledger_id，user 作用域用 user_id（Go 语义与
//     change_log 索引一致）；同时校验上游不变量。
//   - created_at：Go 独有列，上游没有创建时间，取 updated_at。
func deriveChangeLog(row map[string]any) (map[string]any, error) {
	scope := asStringValue(row["scope"])
	ledgerID := row["ledger_id"]
	userID := asStringValue(row["user_id"])
	var scopeKey string
	switch scope {
	case "ledger":
		if ledgerID == nil || asStringValue(ledgerID) == "" {
			return nil, fmt.Errorf("sync_changes scope=ledger 但 ledger_id 为空")
		}
		scopeKey = asStringValue(ledgerID)
	case "user":
		if ledgerID != nil && asStringValue(ledgerID) != "" {
			return nil, fmt.Errorf("sync_changes scope=user 但 ledger_id 非空")
		}
		scopeKey = userID
	default:
		return nil, fmt.Errorf("sync_changes 未知 scope %q", scope)
	}
	if userID == "" {
		return nil, fmt.Errorf("sync_changes user_id 为空")
	}
	updatedAt, err := normalizeTimeValue(row["updated_at"])
	if err != nil {
		return nil, err
	}
	return map[string]any{"scope_key": scopeKey, "created_at": updatedAt}, nil
}

// Tables 是 39 张上游表的完整 disposition（含跳过表），按表名字母序。
var Tables = []TableSpec{
	// ---- 特殊映射表 ----
	{
		Source: "sync_changes",
		Target: "change_log",
		Pairs: []ColPair{
			{Source: "change_id", Target: "seq", Kind: KInt},
			{Source: "user_id", Target: "user_id", Kind: KText},
			{Source: "ledger_id", Target: "ledger_id", Kind: KText},
			{Source: "scope", Target: "scope", Kind: KText},
			{Source: "entity_type", Target: "entity_type", Kind: KText},
			{Source: "entity_sync_id", Target: "entity_sync_id", Kind: KText},
			{Source: "action", Target: "action", Kind: KText},
			{Source: "payload_json", Target: "payload", Kind: KJSON},
			{Source: "updated_at", Target: "updated_at", Kind: KTime},
			{Source: "updated_by_device_id", Target: "updated_by_device_id", Kind: KText},
			{Source: "updated_by_user_id", Target: "updated_by_user_id", Kind: KText},
		},
		TargetPK: []string{"seq"},
		SourcePK: []string{"change_id"},
		Derived:  []string{"scope_key", "created_at"},
		Derive:   deriveChangeLog,
	},
	{
		Source: "sync_cursors",
		Target: "sync_cursors",
		Pairs: []ColPair{
			{Source: "user_id", Target: "user_id", Kind: KText},
			{Source: "device_id", Target: "device_id", Kind: KText},
			{Source: "ledger_external_id", Target: "ledger_external_id", Kind: KText},
			{Source: "last_cursor", Target: "last_cursor", Kind: KInt},
			{Source: "updated_at", Target: "updated_at", Kind: KTime},
		},
		TargetPK: []string{"user_id", "device_id", "ledger_external_id"},
		SourcePK: []string{"user_id", "device_id", "ledger_external_id"},
	},
	{
		Source: "ws_relay_frames",
		Target: "",
		Skip:   true,
		// 上游进程间临时中继帧（0026_ws_relay）：只服务于多进程实时转发，
		// 不承载持久业务状态，Go 为单进程 WS hub，不迁移。
		SkipReason: "transient multi-process WebSocket relay frames; no persistent business state",
	},
	// ---- 其余上游表 ----
	{Source: "annual_reminders", Target: "annual_reminders", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "muted", Target: "muted", Kind: KBool}, {Source: "shown_year", Target: "shown_year", Kind: KInt}, {Source: "shown_at", Target: "shown_at", Kind: KInt}, {Source: "viewed_year", Target: "viewed_year", Kind: KInt}, {Source: "hidden_year", Target: "hidden_year", Kind: KInt}}, TargetPK: []string{"user_id"}},
	{Source: "attachment_files", Target: "attachment_files", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "sha256", Target: "sha256", Kind: KText}, {Source: "size_bytes", Target: "size_bytes", Kind: KInt}, {Source: "mime_type", Target: "mime_type", Kind: KText}, {Source: "file_name", Target: "file_name", Kind: KText}, {Source: "storage_path", Target: "storage_path", Kind: KText}, {Source: "attachment_kind", Target: "attachment_kind", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "audit_logs", Target: "audit_logs", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "action", Target: "action", Kind: KText}, {Source: "metadata_json", Target: "metadata_json", Kind: KJSON}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "backup_artifacts", Target: "backup_artifacts", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "kind", Target: "kind", Kind: KText}, {Source: "file_name", Target: "file_name", Kind: KText}, {Source: "storage_path", Target: "storage_path", Kind: KText}, {Source: "content_type", Target: "content_type", Kind: KText}, {Source: "checksum_sha256", Target: "checksum_sha256", Kind: KText}, {Source: "size_bytes", Target: "size_bytes", Kind: KInt}, {Source: "metadata_json", Target: "metadata_json", Kind: KJSON}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "backup_remotes", Target: "backup_remotes", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "backend_type", Target: "backend_type", Kind: KText}, {Source: "encrypted", Target: "encrypted", Kind: KBool}, {Source: "config_summary", Target: "config_summary", Kind: KJSON}, {Source: "last_test_at", Target: "last_test_at", Kind: KTime}, {Source: "last_test_ok", Target: "last_test_ok", Kind: KBool}, {Source: "last_test_error", Target: "last_test_error", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "updated_at", Target: "updated_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "backup_run_targets", Target: "backup_run_targets", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "run_id", Target: "run_id", Kind: KInt}, {Source: "remote_id", Target: "remote_id", Kind: KInt}, {Source: "status", Target: "status", Kind: KText}, {Source: "started_at", Target: "started_at", Kind: KTime}, {Source: "finished_at", Target: "finished_at", Kind: KTime}, {Source: "bytes_transferred", Target: "bytes_transferred", Kind: KInt}, {Source: "error_message", Target: "error_message", Kind: KText}}, TargetPK: []string{"id"}},
	{Source: "backup_runs", Target: "backup_runs", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "schedule_id", Target: "schedule_id", Kind: KInt}, {Source: "started_at", Target: "started_at", Kind: KTime}, {Source: "finished_at", Target: "finished_at", Kind: KTime}, {Source: "status", Target: "status", Kind: KText}, {Source: "backup_filename", Target: "backup_filename", Kind: KText}, {Source: "bytes_total", Target: "bytes_total", Kind: KInt}, {Source: "error_message", Target: "error_message", Kind: KText}, {Source: "log_text", Target: "log_text", Kind: KText}}, TargetPK: []string{"id"}},
	{Source: "backup_schedule_remotes", Target: "backup_schedule_remotes", Pairs: []ColPair{{Source: "schedule_id", Target: "schedule_id", Kind: KInt}, {Source: "remote_id", Target: "remote_id", Kind: KInt}, {Source: "sort_order", Target: "sort_order", Kind: KInt}}, TargetPK: []string{"schedule_id", "remote_id"}},
	{Source: "backup_schedules", Target: "backup_schedules", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "enabled", Target: "enabled", Kind: KBool}, {Source: "cron_expr", Target: "cron_expr", Kind: KText}, {Source: "cron_effective_at", Target: "cron_effective_at", Kind: KTime}, {Source: "retention_days", Target: "retention_days", Kind: KInt}, {Source: "include_attachments", Target: "include_attachments", Kind: KBool}, {Source: "next_run_at", Target: "next_run_at", Kind: KTime}, {Source: "last_run_at", Target: "last_run_at", Kind: KTime}, {Source: "last_run_status", Target: "last_run_status", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "updated_at", Target: "updated_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "backup_snapshots", Target: "backup_snapshots", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "snapshot_json", Target: "snapshot_json", Kind: KJSONRaw}, {Source: "note", Target: "note", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "device_sync_failures", Target: "device_sync_failures", Pairs: []ColPair{{Source: "device_id", Target: "device_id", Kind: KText}, {Source: "direction", Target: "direction", Kind: KText}, {Source: "incident_id", Target: "incident_id", Kind: KText}, {Source: "failure_count", Target: "failure_count", Kind: KInt}, {Source: "reason", Target: "reason", Kind: KText}, {Source: "first_failed_at", Target: "first_failed_at", Kind: KTime}, {Source: "last_failed_at", Target: "last_failed_at", Kind: KTime}}, TargetPK: []string{"device_id", "direction"}},
	{Source: "devices", Target: "devices", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "platform", Target: "platform", Kind: KText}, {Source: "app_version", Target: "app_version", Kind: KText}, {Source: "os_version", Target: "os_version", Kind: KText}, {Source: "device_model", Target: "device_model", Kind: KText}, {Source: "last_ip", Target: "last_ip", Kind: KText}, {Source: "last_seen_at", Target: "last_seen_at", Kind: KTime}, {Source: "revoked_at", Target: "revoked_at", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "exchange_rate_cache", Target: "exchange_rate_cache", Pairs: []ColPair{{Source: "base_currency", Target: "base_currency", Kind: KText}, {Source: "rate_date", Target: "rate_date", Kind: KText}, {Source: "source", Target: "source", Kind: KText}, {Source: "payload_json", Target: "payload_json", Kind: KJSON}, {Source: "fetched_at", Target: "fetched_at", Kind: KTime}}, TargetPK: []string{"base_currency"}},
	{Source: "ledger_invites", Target: "ledger_invites", Pairs: []ColPair{{Source: "code", Target: "code", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "invited_by", Target: "invited_by", Kind: KText}, {Source: "target_role", Target: "target_role", Kind: KText}, {Source: "expires_at", Target: "expires_at", Kind: KTime}, {Source: "used_at", Target: "used_at", Kind: KTime}, {Source: "used_by", Target: "used_by", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"code"}},
	{Source: "ledger_members", Target: "ledger_members", Pairs: []ColPair{{Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "role", Target: "role", Kind: KText}, {Source: "invited_by", Target: "invited_by", Kind: KText}, {Source: "joined_at", Target: "joined_at", Kind: KTime}}, TargetPK: []string{"ledger_id", "user_id"}},
	{Source: "ledgers", Target: "ledgers", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "external_id", Target: "external_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "currency", Target: "currency", Kind: KText}, {Source: "month_start_day", Target: "month_start_day", Kind: KInt}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "mcp_call_logs", Target: "mcp_call_logs", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "pat_id", Target: "pat_id", Kind: KText}, {Source: "pat_prefix", Target: "pat_prefix", Kind: KText}, {Source: "pat_name", Target: "pat_name", Kind: KText}, {Source: "tool_name", Target: "tool_name", Kind: KText}, {Source: "status", Target: "status", Kind: KText}, {Source: "error_message", Target: "error_message", Kind: KText}, {Source: "args_summary", Target: "args_summary", Kind: KText}, {Source: "duration_ms", Target: "duration_ms", Kind: KInt}, {Source: "client_ip", Target: "client_ip", Kind: KText}, {Source: "called_at", Target: "called_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "mcp_source_references", Target: "mcp_source_references", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "tx_sync_id", Target: "tx_sync_id", Kind: KText}, {Source: "source_system", Target: "source_system", Kind: KText}, {Source: "source_id", Target: "source_id", Kind: KText}, {Source: "metadata_json", Target: "metadata_json", Kind: KJSON}, {Source: "created_by_user_id", Target: "created_by_user_id", Kind: KText}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "mcp_state_records", Target: "mcp_state_records", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "kind", Target: "kind", Kind: KText}, {Source: "revision", Target: "revision", Kind: KInt}, {Source: "status", Target: "status", Kind: KText}, {Source: "data_json", Target: "data_json", Kind: KJSON}, {Source: "next_due_at", Target: "next_due_at", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "updated_at", Target: "updated_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "mcp_write_operations", Target: "mcp_write_operations", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "request_key", Target: "request_key", Kind: KText}, {Source: "request_hash", Target: "request_hash", Kind: KText}, {Source: "kind", Target: "kind", Kind: KText}, {Source: "status", Target: "status", Kind: KText}, {Source: "plan_json", Target: "plan_json", Kind: KJSON}, {Source: "results_json", Target: "results_json", Kind: KJSON}, {Source: "error_json", Target: "error_json", Kind: KJSON}, {Source: "lease_id", Target: "lease_id", Kind: KText}, {Source: "lease_until", Target: "lease_until", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "updated_at", Target: "updated_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "personal_access_tokens", Target: "personal_access_tokens", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "token_hash", Target: "token_hash", Kind: KText}, {Source: "prefix", Target: "prefix", Kind: KText}, {Source: "scopes_json", Target: "scopes_json", Kind: KJSONText}, {Source: "expires_at", Target: "expires_at", Kind: KTime}, {Source: "last_used_at", Target: "last_used_at", Kind: KTime}, {Source: "last_used_ip", Target: "last_used_ip", Kind: KText}, {Source: "revoked_at", Target: "revoked_at", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "read_budget_projection", Target: "read_budget_projection", Pairs: []ColPair{{Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "budget_type", Target: "budget_type", Kind: KText}, {Source: "category_sync_id", Target: "category_sync_id", Kind: KText}, {Source: "amount", Target: "amount", Kind: KFloat}, {Source: "period", Target: "period", Kind: KText}, {Source: "start_day", Target: "start_day", Kind: KInt}, {Source: "enabled", Target: "enabled", Kind: KBool}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}}, TargetPK: []string{"ledger_id", "sync_id"}},
	{Source: "read_tx_projection", Target: "read_tx_projection", Pairs: []ColPair{{Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "tx_type", Target: "tx_type", Kind: KText}, {Source: "amount", Target: "amount", Kind: KFloat}, {Source: "happened_at", Target: "happened_at", Kind: KTime}, {Source: "note", Target: "note", Kind: KText}, {Source: "category_sync_id", Target: "category_sync_id", Kind: KText}, {Source: "category_name", Target: "category_name", Kind: KText}, {Source: "category_kind", Target: "category_kind", Kind: KText}, {Source: "account_sync_id", Target: "account_sync_id", Kind: KText}, {Source: "account_name", Target: "account_name", Kind: KText}, {Source: "from_account_sync_id", Target: "from_account_sync_id", Kind: KText}, {Source: "from_account_name", Target: "from_account_name", Kind: KText}, {Source: "to_account_sync_id", Target: "to_account_sync_id", Kind: KText}, {Source: "to_account_name", Target: "to_account_name", Kind: KText}, {Source: "tags_csv", Target: "tags_csv", Kind: KText}, {Source: "tag_sync_ids_json", Target: "tag_sync_ids_json", Kind: KJSONText}, {Source: "attachments_json", Target: "attachments_json", Kind: KJSONText}, {Source: "pending_attachment_gc_json", Target: "pending_attachment_gc_json", Kind: KJSONText}, {Source: "attachment_gc_after", Target: "attachment_gc_after", Kind: KTime}, {Source: "tx_index", Target: "tx_index", Kind: KInt}, {Source: "created_by_user_id", Target: "created_by_user_id", Kind: KText}, {Source: "last_edited_by_user_id", Target: "last_edited_by_user_id", Kind: KText}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}, {Source: "exclude_from_stats", Target: "exclude_from_stats", Kind: KBool}, {Source: "exclude_from_budget", Target: "exclude_from_budget", Kind: KBool}, {Source: "currency_code", Target: "currency_code", Kind: KText}, {Source: "native_amount", Target: "native_amount", Kind: KFloat}}, TargetPK: []string{"ledger_id", "sync_id"}},
	{Source: "recovery_codes", Target: "recovery_codes", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "code_hash", Target: "code_hash", Kind: KText}, {Source: "used_at", Target: "used_at", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "refresh_tokens", Target: "refresh_tokens", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "device_id", Target: "device_id", Kind: KText}, {Source: "token_hash", Target: "token_hash", Kind: KText}, {Source: "expires_at", Target: "expires_at", Kind: KTime}, {Source: "revoked_at", Target: "revoked_at", Kind: KTime}, {Source: "created_at", Target: "created_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "sync_operation_receipts", Target: "sync_operation_receipts", Pairs: []ColPair{{Source: "device_id", Target: "device_id", Kind: KText}, {Source: "operation_id", Target: "operation_id", Kind: KText}, {Source: "change_id", Target: "change_id", Kind: KInt}, {Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "entity_type", Target: "entity_type", Kind: KText}, {Source: "entity_sync_id", Target: "entity_sync_id", Kind: KText}, {Source: "action", Target: "action", Kind: KText}}, TargetPK: []string{"device_id", "operation_id"}},
	{Source: "sync_push_idempotency", Target: "sync_push_idempotency", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "device_id", Target: "device_id", Kind: KText}, {Source: "idempotency_key", Target: "idempotency_key", Kind: KText}, {Source: "request_hash", Target: "request_hash", Kind: KText}, {Source: "response_json", Target: "response_json", Kind: KJSON}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "expires_at", Target: "expires_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "transaction_move_receipts", Target: "transaction_move_receipts", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "operation_id", Target: "operation_id", Kind: KText}, {Source: "request_hash", Target: "request_hash", Kind: KText}, {Source: "result_json", Target: "result_json", Kind: KJSON}}, TargetPK: []string{"user_id", "operation_id"}},
	{Source: "transaction_move_retirements", Target: "transaction_move_retirements", Pairs: []ColPair{{Source: "ledger_id", Target: "ledger_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}}, TargetPK: []string{"ledger_id", "sync_id"}},
	{Source: "user_account_projection", Target: "user_account_projection", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "account_type", Target: "account_type", Kind: KText}, {Source: "currency", Target: "currency", Kind: KText}, {Source: "initial_balance", Target: "initial_balance", Kind: KFloat}, {Source: "note", Target: "note", Kind: KText}, {Source: "credit_limit", Target: "credit_limit", Kind: KFloat}, {Source: "billing_day", Target: "billing_day", Kind: KInt}, {Source: "payment_due_day", Target: "payment_due_day", Kind: KInt}, {Source: "billing_day_rule", Target: "billing_day_rule", Kind: KText}, {Source: "bank_name", Target: "bank_name", Kind: KText}, {Source: "card_last_four", Target: "card_last_four", Kind: KText}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}, {Source: "hidden", Target: "hidden", Kind: KBool}, {Source: "exclude_from_total", Target: "exclude_from_total", Kind: KBool}}, TargetPK: []string{"user_id", "sync_id"}},
	{Source: "user_category_projection", Target: "user_category_projection", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "kind", Target: "kind", Kind: KText}, {Source: "level", Target: "level", Kind: KInt}, {Source: "sort_order", Target: "sort_order", Kind: KInt}, {Source: "icon", Target: "icon", Kind: KText}, {Source: "icon_type", Target: "icon_type", Kind: KText}, {Source: "custom_icon_path", Target: "custom_icon_path", Kind: KText}, {Source: "icon_cloud_file_id", Target: "icon_cloud_file_id", Kind: KText}, {Source: "icon_cloud_sha256", Target: "icon_cloud_sha256", Kind: KText}, {Source: "parent_name", Target: "parent_name", Kind: KText}, {Source: "parent_sync_id", Target: "parent_sync_id", Kind: KText}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}}, TargetPK: []string{"user_id", "sync_id"}},
	{Source: "user_exchange_rate_projection", Target: "user_exchange_rate_projection", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "base_currency", Target: "base_currency", Kind: KText}, {Source: "quote_currency", Target: "quote_currency", Kind: KText}, {Source: "rate", Target: "rate", Kind: KText}, {Source: "updated_at", Target: "updated_at", Kind: KTime}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}}, TargetPK: []string{"user_id", "sync_id"}},
	{Source: "user_notification_reads", Target: "user_notification_reads", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "notification_id", Target: "notification_id", Kind: KText}}, TargetPK: []string{"user_id", "notification_id"}},
	{Source: "user_profiles", Target: "user_profiles", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KInt}, {Source: "user_id", Target: "user_id", Kind: KText}, {Source: "display_name", Target: "display_name", Kind: KText}, {Source: "avatar_file_id", Target: "avatar_file_id", Kind: KText}, {Source: "avatar_version", Target: "avatar_version", Kind: KInt}, {Source: "income_is_red", Target: "income_is_red", Kind: KBool}, {Source: "theme_primary_color", Target: "theme_primary_color", Kind: KText}, {Source: "appearance_json", Target: "appearance_json", Kind: KJSONText}, {Source: "ai_config_json", Target: "ai_config_json", Kind: KJSONText}, {Source: "primary_currency", Target: "primary_currency", Kind: KText}, {Source: "github_community_json", Target: "github_community_json", Kind: KJSONText}, {Source: "updated_at", Target: "updated_at", Kind: KTime}}, TargetPK: []string{"id"}},
	{Source: "user_tag_projection", Target: "user_tag_projection", Pairs: []ColPair{{Source: "user_id", Target: "user_id", Kind: KText}, {Source: "sync_id", Target: "sync_id", Kind: KText}, {Source: "name", Target: "name", Kind: KText}, {Source: "color", Target: "color", Kind: KText}, {Source: "source_change_id", Target: "source_change_id", Kind: KInt}}, TargetPK: []string{"user_id", "sync_id"}},
	{Source: "users", Target: "users", Pairs: []ColPair{{Source: "id", Target: "id", Kind: KText}, {Source: "email", Target: "email", Kind: KText}, {Source: "password_hash", Target: "password_hash", Kind: KText}, {Source: "is_admin", Target: "is_admin", Kind: KBool}, {Source: "is_enabled", Target: "is_enabled", Kind: KBool}, {Source: "created_at", Target: "created_at", Kind: KTime}, {Source: "totp_secret_encrypted", Target: "totp_secret_encrypted", Kind: KText}, {Source: "totp_enabled", Target: "totp_enabled", Kind: KBool}, {Source: "totp_enabled_at", Target: "totp_enabled_at", Kind: KTime}}, TargetPK: []string{"id"}},
}

// CopyOrder 按外键依赖排列复制顺序（父表先于子表）。
var CopyOrder = []string{
	"users",
	"user_profiles",
	"refresh_tokens",
	"personal_access_tokens",
	"recovery_codes",
	"devices",
	"device_sync_failures",
	"ledgers",
	"ledger_members",
	"ledger_invites",
	"sync_changes",
	"sync_cursors",
	"sync_operation_receipts",
	"transaction_move_receipts",
	"transaction_move_retirements",
	"sync_push_idempotency",
	"user_account_projection",
	"user_category_projection",
	"user_exchange_rate_projection",
	"user_tag_projection",
	"read_tx_projection",
	"read_budget_projection",
	"exchange_rate_cache",
	"attachment_files",
	"audit_logs",
	"mcp_call_logs",
	"mcp_write_operations",
	"mcp_state_records",
	"mcp_source_references",
	"backup_snapshots",
	"backup_artifacts",
	"backup_remotes",
	"backup_schedules",
	"backup_schedule_remotes",
	"backup_runs",
	"backup_run_targets",
	"user_notification_reads",
	"annual_reminders",
}

// SpecByName 返回某张上游表的规格。
func SpecByName(source string) (*TableSpec, bool) {
	for i := range Tables {
		if Tables[i].Source == source {
			return &Tables[i], true
		}
	}
	return nil, false
}

// CopiedSpecs 返回按 CopyOrder 排列的复制规格（不含跳过表）。
func CopiedSpecs() ([]*TableSpec, error) {
	out := make([]*TableSpec, 0, len(CopyOrder))
	for _, name := range CopyOrder {
		spec, ok := SpecByName(name)
		if !ok {
			return nil, fmt.Errorf("复制顺序引用了不存在的表 %s", name)
		}
		if spec.Skip {
			return nil, fmt.Errorf("复制顺序包含已跳过的表 %s", name)
		}
		out = append(out, spec)
	}
	return out, nil
}

// TargetCols 返回 target 列名（Pairs + Derived）。
func (s *TableSpec) TargetCols() []string {
	cols := make([]string, 0, len(s.Pairs)+len(s.Derived))
	for _, p := range s.Pairs {
		cols = append(cols, p.Target)
	}
	cols = append(cols, s.Derived...)
	return cols
}

// SourceCols 返回需要从源表 SELECT 的列（Pairs.Source + Derived 依赖列）。
func (s *TableSpec) SourceCols() []string {
	seen := map[string]bool{}
	var cols []string
	add := func(c string) {
		if c != "" && !seen[c] {
			seen[c] = true
			cols = append(cols, c)
		}
	}
	for _, p := range s.Pairs {
		add(p.Source)
	}
	// Derived 计算只依赖已出现在 Pairs 里的列（scope_key/created_at 由 scope、
	// ledger_id、user_id、updated_at 计算），因此无需额外列。
	return cols
}

func (s *TableSpec) sourcePK() []string {
	if len(s.SourcePK) > 0 {
		return s.SourcePK
	}
	byTarget := map[string]string{}
	for _, p := range s.Pairs {
		byTarget[p.Target] = p.Source
	}
	out := make([]string, 0, len(s.TargetPK))
	for _, t := range s.TargetPK {
		if src, ok := byTarget[t]; ok {
			out = append(out, src)
		} else {
			return s.TargetPK
		}
	}
	return out
}

// GoOnlyTables 是 Go 侧独有、上游 schema 无承载的表（反向导出的 loss 项）。
var GoOnlyTables = []string{"entity", "seq_counter", "schema_migrations", "etl_run", "etl_progress"}

// DroppedColumns 记录 Go 独有、反向导出时会被丢弃的列级数据。
var DroppedColumns = []struct{ Table, Column, Reason string }{
	{"change_log", "created_at", "上游 sync_changes 没有创建时间列；时间含义可由 updated_at 近似但无法无损还原"},
}
