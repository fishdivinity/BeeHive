package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

// rebuildProjectionFromSnapshot 按快照内容重建该 ledger 的投影。
//
// 对应上游 projection.rebuild_from_snapshot + upsert_{tx,account,category,tag,budget}：
// 先清空 ledger-scoped 投影（read_tx_projection / read_budget_projection），再按
// items/accounts/categories/tags/budgets 调用 write.UpsertProjectionRow 回填
// （列转换、分类图标 GC、交易附件 GC 预处理与 write/sync 共用同一入口）。
// user-global 表只 upsert 不清空。
// snapshotObjectMap 把保序 Object 或 map 浅转为 map：顶层/列表项可取字段，
// 嵌套值保持有序树（附件内层对象仍为 pyjson.Object，落盘时保留键序）。
func snapshotObjectMap(raw any) (map[string]any, bool) {
	switch x := raw.(type) {
	case map[string]any:
		return x, true
	case pyjson.Object:
		out := make(map[string]any, len(x))
		for _, m := range x {
			out[m.Key] = m.Value
		}
		return out, true
	default:
		return nil, false
	}
}

func rebuildProjectionFromSnapshot(ctx context.Context, tx *sql.Tx, ledgerID, userID string, snapshot map[string]any, sourceSeq int64, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM read_tx_projection WHERE ledger_id = ?`, ledgerID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM read_budget_projection WHERE ledger_id = ?`, ledgerID); err != nil {
		return err
	}
	txSpec, _ := contract.MergeSpecFor(store.ScopeLedger, "transaction")
	accountSpec, _ := contract.MergeSpecFor(store.ScopeUser, "account")
	categorySpec, _ := contract.MergeSpecFor(store.ScopeUser, "category")
	tagSpec, _ := contract.MergeSpecFor(store.ScopeUser, "tag")
	budgetSpec, _ := contract.MergeSpecFor(store.ScopeLedger, "budget")

	for _, raw := range snapshotList(snapshot["items"]) {
		item, ok := snapshotObjectMap(raw)
		if !ok {
			continue
		}
		if err := restoreUpsertTx(ctx, tx, txSpec, ledgerID, userID, sourceSeq, now, item); err != nil {
			return err
		}
	}
	for _, raw := range snapshotList(snapshot["accounts"]) {
		item, ok := snapshotObjectMap(raw)
		if !ok {
			continue
		}
		if err := restoreUpsertAccount(ctx, tx, accountSpec, userID, sourceSeq, now, item); err != nil {
			return err
		}
	}
	for _, raw := range snapshotList(snapshot["categories"]) {
		item, ok := snapshotObjectMap(raw)
		if !ok {
			continue
		}
		if err := restoreUpsertCategory(ctx, tx, categorySpec, userID, sourceSeq, now, item); err != nil {
			return err
		}
	}
	for _, raw := range snapshotList(snapshot["tags"]) {
		item, ok := snapshotObjectMap(raw)
		if !ok {
			continue
		}
		if err := restoreUpsertTag(ctx, tx, tagSpec, userID, sourceSeq, now, item); err != nil {
			return err
		}
	}
	for _, raw := range snapshotList(snapshot["budgets"]) {
		item, ok := snapshotObjectMap(raw)
		if !ok {
			continue
		}
		if err := restoreUpsertBudget(ctx, tx, budgetSpec, ledgerID, userID, sourceSeq, now, item); err != nil {
			return err
		}
	}
	return nil
}

func snapshotList(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return nil
}

// ---- 上游 _as_str / _as_float / _as_int / _as_bool 等宽松转换 ----

// snapshotText 对齐上游 _as_str：None/空白 → 无值；其余转字符串后 trim。
func snapshotText(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		s := strings.TrimSpace(x)
		return s, s != ""
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case float64:
		return pyjson.FloatRepr(x), true
	case float32:
		return snapshotText(float64(x))
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case json.Number:
		s := strings.TrimSpace(pyjson.NumberString(x))
		return s, s != ""
	default:
		s := strings.TrimSpace(fmt.Sprint(x))
		return s, s != ""
	}
}

func snapshotTextValue(v any) any {
	if s, ok := snapshotText(v); ok {
		return s
	}
	return nil
}

// snapshotFloat 对齐 _as_float：None/不可转 → 0。
func snapshotFloat(v any) float64 {
	if f, ok := snapshotOptFloat(v); ok {
		return f
	}
	return 0
}

// snapshotOptFloat 对齐 _opt_float / _as_float_or_none：None/不可转 → 无值。
func snapshotOptFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case float32:
		return snapshotOptFloat(float64(x))
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// snapshotInt 对齐 _as_int：None/不可转 → def；浮点向零截断。
func snapshotInt(v any, def int64) int64 {
	if n, ok := snapshotOptInt(v); ok {
		return n
	}
	return def
}

// snapshotOptInt 对齐 _opt_int：None/不可转 → 无值。
func snapshotOptInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case float32:
		return snapshotOptInt(float64(x))
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, ok := pyjson.NumberFloat(x); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f), true
		}
		return 0, false
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// snapshotBool 对齐 _as_bool：None → def；字符串命中真值集合为 true，其余 false。
func snapshotBool(v any, def bool) bool {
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
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "y", "t":
			return true
		default:
			return false
		}
	default:
		return def
	}
}

func snapshotTruthy(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return s != ""
	}
	if b, ok := v.(bool); ok {
		return b
	}
	if f, ok := snapshotOptFloat(v); ok {
		return f != 0
	}
	return true
}

// restoreHappenedAt 对齐 _parse_happened_at：缺失/空白/不可解析 → now。
func restoreHappenedAt(v any, now time.Time) string {
	if v == nil {
		return store.FormatTime(now)
	}
	if s, ok := v.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return store.FormatTime(now)
		}
		if t, ok := parseRestoreTime(trimmed); ok {
			return store.FormatTime(t)
		}
		return store.FormatTime(now)
	}
	return store.FormatTime(now)
}

func parseRestoreTime(raw string) (time.Time, bool) {
	normalized := raw
	if strings.HasSuffix(normalized, "Z") || strings.HasSuffix(normalized, "z") {
		normalized = normalized[:len(normalized)-1] + "+00:00"
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999-07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, normalized, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// resolveAccountSyncIDByName 对齐 upstream _resolve_account_sync_id_by_name：
// (user_id, name) 恰好命中一个才返回，否则不补。
func resolveAccountSyncIDByName(ctx context.Context, tx *sql.Tx, userID, name string) (string, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT sync_id FROM user_account_projection
		WHERE user_id = ? AND name = ? LIMIT 2`, userID, name)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0, 2)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if len(ids) == 1 {
		return ids[0], true, nil
	}
	return "", false, nil
}

func restoreUpsertTx(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, ledgerID, userID string, sourceSeq int64, now time.Time, item map[string]any) error {
	syncID, ok := snapshotText(item["syncId"])
	if !ok {
		return nil
	}
	out := map[string]any{"syncId": syncID}

	txType := "expense"
	for _, key := range []string{"txType", "tx_type", "type"} {
		if s, ok := snapshotText(item[key]); ok {
			txType = s
			break
		}
	}
	out["type"] = txType
	out["amount"] = snapshotFloat(item["amount"])
	happened := item["happenedAt"]
	if !snapshotTruthy(happened) {
		happened = item["happened_at"]
	}
	out["happenedAt"] = restoreHappenedAt(happened, now)
	for _, key := range []string{
		"note", "categoryId", "categoryName", "categoryKind",
		"accountId", "accountName", "fromAccountId", "fromAccountName", "toAccountId", "toAccountName",
	} {
		out[key] = snapshotTextValue(item[key])
	}
	// normalize_transaction_accounts（上游 transaction_normalization.py）：
	// kind 用 raw Python truthy 链 txType→tx_type→type→"expense"；仅精确字符串
	// "transfer" 走 transfer 分支清 accountId/accountName，其余清 from/to 四列。
	// 清空必须先于名称唯一回退，否则已失效的残留字段会被重新补出 sync id。
	kind := "expense"
	kindNonTransfer := false
	for _, key := range []string{"txType", "tx_type", "type"} {
		raw, exists := item[key]
		if !exists || !rawPythonTruthy(raw) {
			continue
		}
		if s, ok := raw.(string); ok {
			kind = s
		} else {
			kindNonTransfer = true
		}
		break
	}
	if !kindNonTransfer && kind == "transfer" {
		out["accountId"] = nil
		out["accountName"] = nil
	} else {
		out["fromAccountId"] = nil
		out["fromAccountName"] = nil
		out["toAccountId"] = nil
		out["toAccountName"] = nil
	}
	// tags：数组按逗号拼接去空；否则按 _as_str。
	if list, ok := item["tags"].([]any); ok {
		parts := make([]string, 0, len(list))
		for _, raw := range list {
			if s, ok := snapshotText(raw); ok {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			out["tags"] = strings.Join(parts, ",")
		} else {
			out["tags"] = nil
		}
	} else {
		out["tags"] = snapshotTextValue(item["tags"])
	}
	if list, ok := item["tagIds"].([]any); ok && len(list) > 0 {
		out["tagIds"] = list
	} else {
		out["tagIds"] = nil
	}
	if list, ok := item["attachments"].([]any); ok && len(list) > 0 {
		out["attachments"] = list
	} else {
		out["attachments"] = nil
	}
	txIndexRaw := item["txIndex"]
	if !snapshotTruthy(txIndexRaw) {
		txIndexRaw = item["tx_index"]
	}
	out["txIndex"] = snapshotInt(txIndexRaw, 0)

	creator, creatorOK := snapshotText(item["createdByUserId"])
	updatedBy, updatedByOK := snapshotText(item["updatedByUserId"])
	if !creatorOK {
		if updatedByOK {
			creator, creatorOK = updatedBy, true
		}
	}
	if !updatedByOK {
		if creatorOK {
			updatedBy, updatedByOK = creator, true
		}
	}
	out["createdByUserId"] = nil
	if creatorOK {
		out["createdByUserId"] = creator
	}
	out["updatedByUserId"] = nil
	if updatedByOK {
		out["updatedByUserId"] = updatedBy
	}
	out["excludeFromStats"] = snapshotBool(item["excludeFromStats"], false)
	out["excludeFromBudget"] = snapshotBool(item["excludeFromBudget"], false)
	out["currencyCode"] = snapshotTextValue(item["currencyCode"])
	out["nativeAmount"] = nil
	if f, ok := snapshotOptFloat(item["nativeAmount"]); ok {
		out["nativeAmount"] = f
	}

	for _, pair := range [][2]string{
		{"accountId", "accountName"},
		{"fromAccountId", "fromAccountName"},
		{"toAccountId", "toAccountName"},
	} {
		if out[pair[0]] != nil {
			continue
		}
		name, ok := out[pair[1]].(string)
		if !ok || name == "" {
			continue
		}
		id, found, err := resolveAccountSyncIDByName(ctx, tx, userID, name)
		if err != nil {
			return err
		}
		if found {
			out[pair[0]] = id
		}
	}
	return write.UpsertProjectionRow(ctx, tx, spec, ledgerID, userID, sourceSeq, syncID, out, now)
}

// rawPythonTruthy 对齐 Python 的 bool(raw) 真值判定（空串/0/0.0/False/None/
// 空容器为假；字符串两端空白不 trim，非空即为真）。
func rawPythonTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f != 0
		}
		return x.String() != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func restoreUpsertAccount(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, userID string, sourceSeq int64, now time.Time, item map[string]any) error {
	syncID, ok := snapshotText(item["syncId"])
	if !ok {
		return nil
	}
	excludeFromTotal := snapshotBool(item["excludeFromTotal"], false)
	if _, present := item["excludeFromTotal"]; !present {
		if raw, present := item["exclude_from_total"]; present {
			excludeFromTotal = snapshotBool(raw, false)
		} else {
			var old int64
			err := tx.QueryRowContext(ctx, `SELECT exclude_from_total FROM user_account_projection WHERE user_id = ? AND sync_id = ?`, userID, syncID).Scan(&old)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			excludeFromTotal = err == nil && old != 0
		}
	}
	out := map[string]any{
		"syncId":           syncID,
		"name":             snapshotTextValue(item["name"]),
		"type":             snapshotTextValue(item["type"]),
		"currency":         snapshotTextValue(item["currency"]),
		"initialBalance":   snapshotFloat(item["initialBalance"]),
		"note":             snapshotTextValue(item["note"]),
		"creditLimit":      nil,
		"billingDay":       nil,
		"paymentDueDay":    nil,
		"bankName":         snapshotTextValue(item["bankName"]),
		"cardLastFour":     snapshotTextValue(item["cardLastFour"]),
		"hidden":           snapshotBool(item["hidden"], false),
		"excludeFromTotal": excludeFromTotal,
	}
	if f, ok := snapshotOptFloat(item["creditLimit"]); ok {
		out["creditLimit"] = f
	}
	if n, ok := snapshotOptInt(item["billingDay"]); ok {
		out["billingDay"] = n
	}
	if n, ok := snapshotOptInt(item["paymentDueDay"]); ok {
		out["paymentDueDay"] = n
	}
	return write.UpsertProjectionRow(ctx, tx, spec, userID, userID, sourceSeq, syncID, out, now)
}

func restoreUpsertCategory(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, userID string, sourceSeq int64, now time.Time, item map[string]any) error {
	syncID, ok := snapshotText(item["syncId"])
	if !ok {
		return nil
	}
	kindVal := snapshotTextValue(item["kind"])
	out := map[string]any{
		"syncId":          syncID,
		"name":            snapshotTextValue(item["name"]),
		"kind":            kindVal,
		"level":           nil,
		"sortOrder":       nil,
		"icon":            snapshotTextValue(item["icon"]),
		"iconType":        snapshotTextValue(item["iconType"]),
		"customIconPath":  snapshotTextValue(item["customIconPath"]),
		"iconCloudFileId": snapshotTextValue(item["iconCloudFileId"]),
		"iconCloudSha256": snapshotTextValue(item["iconCloudSha256"]),
	}
	if raw, exists := item["level"]; exists && raw != nil {
		out["level"] = snapshotInt(raw, 0)
	}
	if raw, exists := item["sortOrder"]; exists && raw != nil {
		out["sortOrder"] = snapshotInt(raw, 0)
	}
	parentName, parentNameOK := snapshotText(item["parentName"])
	parentSyncID, parentSyncIDOK := snapshotText(item["parentSyncId"])
	kind, kindOK := kindVal.(string)
	if !parentSyncIDOK && parentNameOK && parentName != "" {
		rows, err := tx.QueryContext(ctx, `SELECT sync_id FROM user_category_projection
			WHERE user_id = ? AND name = ? AND `+kindPredicate(kindOK)+` AND COALESCE(level, 1) = 1 AND sync_id != ?`,
			categoryKindArgs(userID, parentName, kindOK, kind, syncID)...)
		if err != nil {
			return err
		}
		ids := make([]string, 0, 2)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(ids) == 1 {
			parentSyncID, parentSyncIDOK = ids[0], true
		}
	}
	if parentSyncIDOK {
		var parentNameRaw sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT name FROM user_category_projection
			WHERE user_id = ? AND sync_id = ? AND `+kindPredicate(kindOK)+` AND COALESCE(level, 1) = 1`,
			categoryKindArgs(userID, parentSyncID, kindOK, kind)...).Scan(&parentNameRaw)
		if err == nil {
			if parentNameRaw.Valid && strings.TrimSpace(parentNameRaw.String) != "" {
				parentName, parentNameOK = strings.TrimSpace(parentNameRaw.String), true
			} else {
				parentName, parentNameOK = "", false
			}
		} else if err != sql.ErrNoRows {
			return err
		}
	}
	out["parentName"] = nil
	if parentNameOK {
		out["parentName"] = parentName
	}
	out["parentSyncId"] = nil
	if parentSyncIDOK {
		out["parentSyncId"] = parentSyncID
	}
	return write.UpsertProjectionRow(ctx, tx, spec, userID, userID, sourceSeq, syncID, out, now)
}

func kindPredicate(kindOK bool) string {
	if kindOK {
		return "kind = ?"
	}
	return "kind IS NULL"
}

func categoryKindArgs(first, second string, kindOK bool, kind string, rest ...any) []any {
	args := make([]any, 0, 3+len(rest))
	args = append(args, first, second)
	if kindOK {
		args = append(args, kind)
	}
	args = append(args, rest...)
	return args
}

func restoreUpsertTag(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, userID string, sourceSeq int64, now time.Time, item map[string]any) error {
	syncID, ok := snapshotText(item["syncId"])
	if !ok {
		return nil
	}
	out := map[string]any{
		"syncId": syncID,
		"name":   snapshotTextValue(item["name"]),
		"color":  snapshotTextValue(item["color"]),
	}
	return write.UpsertProjectionRow(ctx, tx, spec, userID, userID, sourceSeq, syncID, out, now)
}

func restoreUpsertBudget(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, ledgerID, userID string, sourceSeq int64, now time.Time, item map[string]any) error {
	syncID, ok := snapshotText(item["syncId"])
	if !ok {
		return nil
	}
	out := map[string]any{
		"syncId":     syncID,
		"type":       snapshotTextValue(item["type"]),
		"categoryId": snapshotTextValue(item["categoryId"]),
		"amount":     nil,
		"period":     snapshotTextValue(item["period"]),
		"startDay":   nil,
		"enabled":    snapshotBool(item["enabled"], true),
	}
	if raw, exists := item["amount"]; exists && raw != nil {
		out["amount"] = snapshotFloat(raw)
	}
	if raw, exists := item["startDay"]; exists && raw != nil {
		out["startDay"] = snapshotInt(raw, 1)
	}
	return write.UpsertProjectionRow(ctx, tx, spec, ledgerID, userID, sourceSeq, syncID, out, now)
}
