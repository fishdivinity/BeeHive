package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/contract"
	payloadpkg "github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// readProjectionPayload 按 contract.MergeSpecs 读一行投影，把列值还原到
// payload（camelCase）空间。返回的 sourceSeq 用于 expected_revision / winner 排序。
//
// 列的转换规则与 internal/sync/merge.go 的 columnToPayload 保持一致；
// 两者都是 contract.MergeSpecs 的消费者。
func readProjectionPayload(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, syncID string) (map[string]any, int64, bool, error) {
	scopeCol := "user_id"
	if spec.Scope == store.ScopeLedger {
		scopeCol = "ledger_id"
	}
	cols := make([]string, 0, len(spec.Fields)+1)
	for _, f := range spec.Fields {
		cols = append(cols, f.Column)
	}
	cols = append(cols, "source_change_id")
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s = ? AND sync_id = ?",
		strings.Join(cols, ", "), spec.Table, scopeCol)
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := tx.QueryRowContext(ctx, query, scopeKey, syncID).Scan(ptrs...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, false, nil
		}
		return nil, 0, false, fmt.Errorf("读投影 %s/%s：%w", spec.Table, syncID, err)
	}
	out := make(map[string]any, len(spec.Fields))
	for i, f := range spec.Fields {
		out[f.Key] = columnToPayload(f.Column, f.Transform, vals[i])
	}
	var sourceSeq int64
	switch x := vals[len(vals)-1].(type) {
	case int64:
		sourceSeq = x
	case int:
		sourceSeq = int64(x)
	case float64:
		sourceSeq = int64(x)
	case []byte:
		sourceSeq, _ = strconv.ParseInt(string(x), 10, 64)
	case string:
		sourceSeq, _ = strconv.ParseInt(x, 10, 64)
	}
	return out, sourceSeq, true, nil
}

func columnToPayload(column, transform string, raw any) any {
	if raw == nil {
		return nil
	}
	switch transform {
	case "iso":
		s, ok := bytesToString(raw)
		if !ok {
			return raw
		}
		if t, ok := parseTimeValue(s); ok {
			return formatISO(t)
		}
		return s
	case "json":
		s, ok := bytesToString(raw)
		if !ok {
			return nil
		}
		if strings.TrimSpace(s) == "" {
			return nil
		}
		return jsonAnyValue(s)
	}
	switch column {
	case "hidden", "enabled", "exclude_from_stats", "exclude_from_budget", "exclude_from_total":
		return looseBool(sqlValueToGo(raw), false)
	}
	return sqlValueToGo(raw)
}

func bytesToString(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		return x, true
	case []byte:
		return string(x), true
	default:
		return "", false
	}
}

func sqlValueToGo(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func jsonAnyValue(s string) any {
	v, err := pyjson.DecodeOrdered([]byte(s))
	if err != nil {
		return nil
	}
	return v
}

// projectColumnValue 把 payload（camelCase）值转成投影列值。规则与
// internal/sync/projection.go 的 projectionColumnValue 对齐，覆盖本包写入的实体。
func projectColumnValue(spec contract.MergeSpec, field contract.MergeField, payload map[string]any, syncID string, now time.Time) any {
	val := payload[field.Key]
	switch field.Column {
	case "sync_id":
		s := looseString(val)
		if s == nil || *s == "" {
			return syncID
		}
		return *s
	case "name", "account_type", "currency", "note", "bank_name", "card_last_four",
		"kind", "icon", "icon_type", "custom_icon_path", "icon_cloud_file_id", "icon_cloud_sha256",
		"parent_name", "parent_sync_id", "color", "budget_type", "category_sync_id", "period",
		"tx_type", "category_name", "category_kind", "account_sync_id", "account_name",
		"from_account_sync_id", "from_account_name", "to_account_sync_id", "to_account_name",
		"created_by_user_id", "last_edited_by_user_id", "currency_code":
		return derefString(looseString(val))
	case "base_currency", "quote_currency":
		s := looseString(val)
		if s == nil {
			return nil
		}
		return strings.ToUpper(*s)
	case "rate":
		s := looseString(val)
		if s == nil {
			return ""
		}
		return *s
	case "tags_csv":
		return tagsCSVValue(val)
	case "tag_sync_ids_json":
		return tagSyncIDsJSON(val)
	case "attachments_json":
		return attachmentsJSON(val)
	case "initial_balance":
		return looseFloat(val, 0)
	case "credit_limit":
		return floatPtrToAny(looseFloatOrNil(val))
	case "billing_day_rule":
		s := looseString(val)
		if s == nil {
			return nil
		}
		switch *s {
		case "next_cycle", "current_cycle":
			return *s
		default:
			return nil
		}
	case "amount":
		if spec.Entity == "budget" {
			return floatPtrToAny(looseFloatOrNil(val))
		}
		return looseFloat(val, 0)
	case "native_amount":
		return floatPtrToAny(looseFloatOrNil(val))
	case "billing_day", "payment_due_day", "level", "sort_order":
		return intPtrToAny(looseIntOrNil(val))
	case "tx_index":
		return looseInt(val, 0)
	case "start_day":
		if spec.Entity == "budget" {
			if val == nil {
				return nil
			}
			return looseInt(val, 1)
		}
		return intPtrToAny(looseIntOrNil(val))
	case "hidden", "enabled", "exclude_from_stats", "exclude_from_budget", "exclude_from_total":
		def := false
		if field.Column == "enabled" {
			def = true
		}
		return boolToInt(looseBool(val, def))
	case "happened_at", "updated_at":
		return timeColumnValue(val, now)
	default:
		if field.Transform == "iso" {
			return timeColumnValue(val, now)
		}
		if field.Transform == "json" {
			return encodeJSONColumn(val)
		}
		return val
	}
}

func derefString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intPtrToAny(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func floatPtrToAny(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func encodeJSONColumn(v any) any {
	if v == nil {
		return nil
	}
	if x, ok := v.(string); ok {
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		if json.Valid([]byte(s)) {
			return s
		}
		b, err := pyjson.Dumps(x)
		if err != nil {
			return nil
		}
		return string(b)
	}
	b, err := pyjson.Dumps(v)
	if err != nil {
		return nil
	}
	return string(b)
}

func tagsCSVValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := looseString(item); s != nil && *s != "" {
				parts = append(parts, *s)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return strings.Join(parts, ",")
	case []string:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			item = strings.TrimSpace(item)
			if item != "" {
				parts = append(parts, item)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return strings.Join(parts, ",")
	default:
		s := looseString(v)
		if s == nil || *s == "" {
			return nil
		}
		return *s
	}
}

// tagSyncIDsJSON 将空数组落为 NULL（不是 "[]"）。
func tagSyncIDsJSON(v any) any {
	if v == nil {
		return nil
	}
	switch a := v.(type) {
	case []string:
		if len(a) == 0 {
			return nil
		}
		b, err := pyjson.Dumps(a)
		if err != nil {
			return nil
		}
		return string(b)
	case []any:
		if len(a) == 0 {
			return nil
		}
		b, err := pyjson.Dumps(a)
		if err != nil {
			return nil
		}
		return string(b)
	default:
		return nil
	}
}

// attachmentsJSON 保留三态：nil → NULL，[] → "[]"，有值 → JSON。
func attachmentsJSON(v any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case []any:
		b, err := pyjson.Dumps(x)
		if err != nil {
			return nil
		}
		return string(b)
	case []string:
		b, err := pyjson.Dumps(x)
		if err != nil {
			return nil
		}
		return string(b)
	default:
		return encodeJSONColumn(v)
	}
}

func timeColumnValue(v any, now time.Time) any {
	if t, ok := parseTimeValue(v); ok {
		return store.FormatTime(t)
	}
	return store.FormatTime(now)
}

// upsertProjectionRow 按 contract.MergeSpecs 写一行投影（ON CONFLICT 更新所有非主键列）。
func upsertProjectionRow(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, ownerUserID string, sourceSeq int64, syncID string, payload map[string]any, now time.Time) error {
	// Material 分类的空 icon 回退集中在写投影的唯一入口：Web 写、同步 apply、
	// 管理端 snapshot rebuild 都经这里落 user_category_projection，避免漏接某条路径。
	if spec.Entity == "category" && spec.Scope == store.ScopeUser {
		payload = EnsureMaterialCategoryIcon(payload)
	}
	var (
		txPendingJSON any
		txGCAfter     any
		txRemoved     []string
	)
	if spec.Entity == "transaction" {
		var err error
		txPendingJSON, txGCAfter, txRemoved, err = attach.PrepareTxAttachmentGC(
			ctx, tx, scopeKey, syncID, payload["attachments"], now)
		if err != nil {
			return err
		}
	}
	var prevCategoryIcon string
	if spec.Entity == "category" && spec.Scope == store.ScopeUser {
		var icon sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT icon_cloud_file_id FROM user_category_projection
			WHERE user_id = ? AND sync_id = ?`, scopeKey, syncID).Scan(&icon)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("读分类旧图标：%w", err)
		}
		if icon.Valid {
			prevCategoryIcon = strings.TrimSpace(icon.String)
		}
	}
	cols := make([]string, 0, len(spec.Fields)+4)
	vals := make([]any, 0, len(spec.Fields)+4)
	for _, field := range spec.Fields {
		cols = append(cols, field.Column)
		vals = append(vals, projectColumnValue(spec, field, payload, syncID, now))
	}
	if spec.Scope == store.ScopeUser {
		cols = append(cols, "user_id")
		vals = append(vals, scopeKey)
	} else {
		cols = append(cols, "ledger_id", "user_id")
		vals = append(vals, scopeKey, ownerUserID)
	}
	cols = append(cols, "source_change_id")
	vals = append(vals, sourceSeq)
	if spec.Entity == "transaction" && spec.Scope == store.ScopeLedger {
		cols = append(cols, "pending_attachment_gc_json", "attachment_gc_after")
		vals = append(vals, txPendingJSON, txGCAfter)
	}

	pk := []string{"sync_id"}
	if spec.Scope == store.ScopeUser {
		pk = append(pk, "user_id")
	} else {
		pk = append(pk, "ledger_id")
	}
	pkSet := map[string]bool{}
	for _, c := range pk {
		pkSet[c] = true
	}
	placeholders := make([]string, len(cols))
	for i := range cols {
		placeholders[i] = "?"
	}
	var updates []string
	for _, c := range cols {
		if !pkSet[c] {
			updates = append(updates, c+" = excluded."+c)
		}
	}
	stmt := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s) ON CONFLICT(%s) DO UPDATE SET %s`,
		spec.Table, strings.Join(cols, ", "), strings.Join(placeholders, ", "),
		strings.Join(pk, ", "), strings.Join(updates, ", "))
	if len(updates) == 0 {
		stmt = fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s) ON CONFLICT(%s) DO NOTHING`,
			spec.Table, strings.Join(cols, ", "), strings.Join(placeholders, ", "),
			strings.Join(pk, ", "))
	}
	if _, err := tx.ExecContext(ctx, stmt, vals...); err != nil {
		return fmt.Errorf("写投影 %s/%s/%s：%w", spec.Table, scopeKey, syncID, err)
	}
	if spec.Entity == "transaction" && spec.Scope == store.ScopeLedger &&
		txPendingJSON == nil && len(txRemoved) > 0 {
		attach.ScheduleUserGC(ctx, ownerUserID, txRemoved)
	}
	if spec.Entity == "category" && spec.Scope == store.ScopeUser && prevCategoryIcon != "" {
		var newIcon sql.NullString
		if p := looseString(payload["iconCloudFileId"]); p != nil {
			newIcon = sql.NullString{String: strings.TrimSpace(*p), Valid: true}
		}
		if strings.TrimSpace(newIcon.String) != prevCategoryIcon {
			attach.ScheduleUserGC(ctx, ownerUserID, []string{prevCategoryIcon})
		}
	}
	return nil
}

func looseString(v any) *string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s := strings.TrimSpace(x)
		return &s
	case []byte:
		s := strings.TrimSpace(string(x))
		return &s
	case bool:
		s := strconv.FormatBool(x)
		return &s
	case float64:
		s := pyjson.FloatRepr(x)
		return &s
	case float32:
		s := pyjson.FloatRepr(float64(x))
		return &s
	case int:
		s := strconv.Itoa(x)
		return &s
	case int64:
		s := strconv.FormatInt(x, 10)
		return &s
	case json.Number:
		s := pyjson.NumberString(x)
		return &s
	default:
		return nil
	}
}

func looseFloat(v any, def float64) float64 {
	switch x := v.(type) {
	case nil:
		return def
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		if !ok {
			return def
		}
		return f
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return def
		}
		return f
	default:
		return def
	}
}

func looseFloatOrNil(v any) *float64 {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case float64:
		return &x
	case float32:
		f := float64(x)
		return &f
	case int:
		f := float64(x)
		return &f
	case int64:
		f := float64(x)
		return &f
	case bool:
		f := 0.0
		if x {
			f = 1.0
		}
		return &f
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		if !ok {
			return nil
		}
		return &f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil
		}
		return &f
	default:
		return nil
	}
}

func looseInt(v any, def int64) int64 {
	switch x := v.(type) {
	case nil:
		return def
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, ok := pyjson.NumberFloat(x); ok {
			return int64(f)
		}
		return def
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return def
		}
		return i
	default:
		return def
	}
}

func looseIntOrNil(v any) *int64 {
	if v == nil {
		return nil
	}
	if _, ok := v.(bool); ok {
		return nil
	}
	i := looseInt(v, 0)
	return &i
}

// looseBool 的真值集合与上游 _as_bool 一致。
func looseBool(v any, def bool) bool {
	switch x := v.(type) {
	case nil:
		return def
	case bool:
		return x
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		return pyjson.NumberTruthy(x)
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		switch s {
		case "true", "1", "yes", "y", "t":
			return true
		case "false", "0", "no", "n", "f", "":
			return false
		default:
			return def
		}
	default:
		return def
	}
}

// parseTimeValue 接受 time.Time、RFC3339 与落盘/naive 形态（naive 按 UTC）。
func parseTimeValue(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x.UTC(), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
		} {
			if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
				return t.UTC(), true
			}
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

// fullTransactionChange 对齐上游 full_transaction_change：Web 写交易发出完整的
// 交易事件，显式带 note/tags/tagIds 默认值，避免客户端把缺失键读作"保留旧值"。
func fullTransactionChange(item map[string]any) map[string]any {
	out := map[string]any{"note": nil, "tags": "", "tagIds": []any{}}
	maps.Copy(out, item)
	return out
}

// txReemitWire 由投影 item 重建补发 wire：updatedByUserId 只用于投影列，
// 不进入 wire 事件键集合（与上游 snapshot 补发形状一致）。
func txReemitWire(item map[string]any) map[string]any {
	out := fullTransactionChange(item)
	delete(out, "updatedByUserId")
	return out
}

// nonNilWire 复制 payload 并删除值为 nil 的键（仅用于 update 事件形状；
// 投影仍按原 payload 写 NULL）。
func nonNilWire(item map[string]any) map[string]any {
	out := make(map[string]any, len(item))
	for k, v := range item {
		if v == nil {
			continue
		}
		out[k] = v
	}
	return out
}

// normalizeTransactionAccounts 按 tx type 裁剪账户字段并显式写 null，
// 让保存了旧字段的设备收到清空指令。
func normalizeTransactionAccounts(payload map[string]any) map[string]any {
	out := make(map[string]any, len(payload)+4)
	maps.Copy(out, payload)
	kind := ""
	for _, k := range []string{"txType", "tx_type", "type"} {
		if s := looseString(out[k]); s != nil && *s != "" {
			kind = *s
			break
		}
	}
	if kind == "" {
		kind = "expense"
	}
	if kind == "transfer" {
		out["accountId"] = nil
		out["accountName"] = nil
	} else {
		out["fromAccountId"] = nil
		out["fromAccountName"] = nil
		out["toAccountId"] = nil
		out["toAccountName"] = nil
	}
	return out
}

// normalizeTxTags 对齐上游 _normalize_tx_tags：接受逗号串或字符串数组，
// trim、去空、去重保序；空返回 nil。
func normalizeTxTags(raw any) any {
	switch x := raw.(type) {
	case nil:
		return nil
	case string:
		parts := splitCSVTags(x)
		if len(parts) == 0 {
			return nil
		}
		return strings.Join(parts, ",")
	case []string:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			item = strings.TrimSpace(item)
			if item != "" && !containsString(parts, item) {
				parts = append(parts, item)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return strings.Join(parts, ",")
	case []any:
		parts := make([]string, 0, len(x))
		for _, raw := range x {
			s := strings.TrimSpace(stringValue(raw))
			if s != "" && !containsString(parts, s) {
				parts = append(parts, s)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return strings.Join(parts, ",")
	default:
		return nil
	}
}

func splitCSVTags(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		name := strings.TrimSpace(part)
		if name != "" && !containsString(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	return slices.Contains(list, want)
}

// normalizeTagIDs 对齐上游：接受数组，trim、去空、去重保序；其它类型返回 nil。
func normalizeTagIDs(raw any) ([]string, bool) {
	var items []any
	switch x := raw.(type) {
	case []any:
		items = x
	case []string:
		out := make([]string, 0, len(x))
		for _, v := range x {
			v = strings.TrimSpace(v)
			if v != "" && !containsString(out, v) {
				out = append(out, v)
			}
		}
		return out, true
	default:
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, v := range items {
		s := strings.TrimSpace(stringValue(v))
		if s != "" && !containsString(out, s) {
			out = append(out, s)
		}
	}
	return out, true
}

func rescaleNativeAmount(oldAmount, oldNative, newAmount float64) float64 {
	if oldAmount == 0 || oldNative == oldAmount {
		return newAmount
	}
	return oldNative / oldAmount * newAmount
}

func finiteFloat(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func encodeWirePayload(payload map[string]any) ([]byte, error) {
	return payloadpkg.EncodeFields(payload)
}

// emptyWirePayload 编码 delete 事件的固定空对象，复用统一编码边界。
func emptyWirePayload() ([]byte, error) {
	return encodeWirePayload(map[string]any{})
}

// TagsCSVValue 是 write 与 sync 共用的 tags 列转换：空数组/空白串统一 NULL。
func TagsCSVValue(v any) any { return tagsCSVValue(v) }

// TagSyncIDsJSON 是 write 与 sync 共用的 tagIds 列转换：空数组/非数组 → NULL。
func TagSyncIDsJSON(v any) any { return tagSyncIDsJSON(v) }

// AttachmentsJSON 保留三态：nil → NULL，[] → "[]"，有值 → JSON。
func AttachmentsJSON(v any) any { return attachmentsJSON(v) }

// ProjectionColumnValue 是按 contract.MergeSpecs 把 payload 值落列的唯一转换入口。
func ProjectionColumnValue(spec contract.MergeSpec, field contract.MergeField, payload map[string]any, syncID string, now time.Time) any {
	return projectColumnValue(spec, field, payload, syncID, now)
}

// UpsertProjectionRow 是 write 与 sync 共用的投影行写入入口（ON CONFLICT 全列更新）。
func UpsertProjectionRow(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, ownerUserID string, sourceSeq int64, syncID string, payload map[string]any, now time.Time) error {
	return upsertProjectionRow(ctx, tx, spec, scopeKey, ownerUserID, sourceSeq, syncID, payload, now)
}
