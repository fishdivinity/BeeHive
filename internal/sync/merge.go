package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

// readProjectionPayload 按 contract.MergeSpecs 读一行投影并把列值还原到 payload 空间。
func readProjectionPayload(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, syncID string) (map[string]any, bool, error) {
	scopeCol := "user_id"
	if spec.Scope == ScopeLedger {
		scopeCol = "ledger_id"
	}
	cols := make([]string, 0, len(spec.Fields))
	for _, f := range spec.Fields {
		cols = append(cols, f.Column)
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s = ? AND sync_id = ?",
		strings.Join(cols, ", "), spec.Table, scopeCol)
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	row := tx.QueryRowContext(ctx, query, scopeKey, syncID)
	if err := row.Scan(ptrs...); err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("读投影 %s/%s：%w", spec.Table, syncID, err)
	}
	out := make(map[string]any, len(spec.Fields))
	for i, f := range spec.Fields {
		out[f.Key] = columnToPayload(f.Column, f.Transform, vals[i])
	}
	return out, true, nil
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
		if t, ok := parseLooseTime(s); ok {
			return formatTimestamp(t)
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
		// JSON 列上游只存数组；unwrap 后返回数组本身而不是对象。
		return jsonAnyValue(s)
	}
	switch column {
	case "hidden", "enabled", "exclude_from_stats", "exclude_from_budget", "exclude_from_total":
		return looseBool(sqlValueToGo(raw), false)
	}
	if b, ok := raw.([]byte); ok {
		return string(b)
	}
	return raw
}

func jsonAnyValue(s string) any {
	dec := newJSONDecoder(s)
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}

func sqlValueToGo(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

// mergeWithExisting 按 merge 规格合并现有投影：existing 中 spec 列出的字段做底，
// payload 中非 null 的值覆盖；null 与缺键都保留旧值。返回 (merged, existing, found)。
func mergeWithExisting(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, syncID string, payload map[string]any) (map[string]any, map[string]any, bool, error) {
	existing, found, err := readProjectionPayload(ctx, tx, spec, scopeKey, syncID)
	if err != nil {
		return nil, nil, false, err
	}
	if !found {
		out := cloneMap(payload)
		if spec.Entity == "transaction" {
			out = normalizeTransactionAccounts(out)
		}
		return out, nil, false, nil
	}
	merged := make(map[string]any, len(existing)+len(payload))
	maps.Copy(merged, existing)
	for k, v := range payload {
		if v != nil {
			merged[k] = v
		}
	}
	if spec.Entity == "transaction" {
		// note 与 tags/tagIds 是三态字段：键出现即生效，值为 null 表示显式清空。
		if _, ok := payload["note"]; ok {
			merged["note"] = payload["note"]
		}
		if _, ok := payload["tags"]; ok {
			merged["tags"] = payload["tags"]
		}
		if _, ok := payload["tagIds"]; ok {
			merged["tagIds"] = payload["tagIds"]
		}
		if _, hasTags := payload["tags"]; !hasTags {
			if _, hasIDs := payload["tagIds"]; hasIDs {
				merged["tags"] = nil
			}
		}
		if _, hasIDs := payload["tagIds"]; !hasIDs {
			if _, hasTags := payload["tags"]; hasTags {
				merged["tagIds"] = nil
			}
		}
		merged = syncNativeAmountAfterMerge(existing, payload, merged)
		merged = normalizeTransactionAccounts(merged)
	}
	if spec.Scope == ScopeUser && spec.Entity == "category" {
		// 合并后是根分类：清空父字段（上游 merge_with_existing_user 语义）。
		// 旧客户端把二级升一级时可能只改 level 或带陈旧父字段，不能依赖它显式清空。
		if isLevelOne(merged["level"]) {
			merged["parentSyncId"] = ""
			merged["parentName"] = ""
		} else if _, hasParentID := payload["parentSyncId"]; !hasParentID {
			// 旧客户端兼容：仅当原始 payload 不含 parentSyncId 且含 parentName 时，
			// 用 parentName 在同用户同 kind 的 root 中唯一解析。
			if rawName, hasName := payload["parentName"]; hasName && rawName != nil {
				parentName := ""
				if s := looseString(rawName); s != nil {
					parentName = strings.TrimSpace(*s)
				}
				if parentName != "" {
					ids, err := findParentCategoryIDs(ctx, tx, scopeKey, parentName, looseString(merged["kind"]), syncID)
					if err != nil {
						return nil, nil, false, err
					}
					if len(ids) == 1 {
						merged["parentSyncId"] = ids[0]
					}
				}
			}
		}
	}
	return merged, existing, true, nil
}

func isLevelOne(v any) bool {
	// 对齐 Python `merged.get("level") == 1`：数值 1 与 True 都命中；字符串不算。
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x == 1
	case int64:
		return x == 1
	case float32:
		return x == 1
	case float64:
		return x == 1
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 1
	default:
		return false
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

// normalizeTransactionAccounts 与上游 transaction_normalization 一致：
// 按 tx_type 裁剪账户字段并显式写 null，让保存了旧字段的设备收到清空指令。
func normalizeTransactionAccounts(payload map[string]any) map[string]any {
	out := cloneMap(payload)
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

func syncNativeAmountAfterMerge(existing, payload, merged map[string]any) map[string]any {
	if payload["amount"] == nil || payload["nativeAmount"] != nil {
		return merged
	}
	if existing["nativeAmount"] == nil {
		return merged
	}
	oldNativeVal, ok := toFloat(existing["nativeAmount"])
	if !ok {
		return merged
	}
	newAmount, okNew := toFloat(payload["amount"])
	oldAmount, okOld := toFloat(existing["amount"])
	if !okOld {
		oldAmount = 0
	}
	if !okNew || newAmount == oldAmount {
		return merged
	}
	merged["nativeAmount"] = rescaleNativeAmount(oldAmount, oldNativeVal, newAmount)
	return merged
}

func rescaleNativeAmount(oldAmount, oldNative, newAmount float64) float64 {
	if oldAmount == 0 || oldNative == oldAmount {
		return newAmount
	}
	return oldNative / oldAmount * newAmount
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		return f, ok
	case string:
		var f float64
		_, err := fmt.Sscanf(strings.TrimSpace(x), "%g", &f)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}
