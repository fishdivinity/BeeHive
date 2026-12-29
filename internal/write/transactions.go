package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

func txProjectionSpec() contract.MergeSpec {
	spec, _ := contract.MergeSpecFor(store.ScopeLedger, "transaction")
	return spec
}

func validTxType(s string) bool {
	switch s {
	case "expense", "income", "transfer":
		return true
	}
	return false
}

// parseExpectedRevision 校验 PATCH/DELETE 的 expected_revision：缺键或 null 忽略；
// 存在则必须是非负整数（拒绝 bool/字符串/小数/负数/NaN/Inf）。
func parseExpectedRevision(payload map[string]any) (int64, bool, error) {
	v, ok := payload["expected_revision"]
	if !ok || v == nil {
		return 0, false, nil
	}
	bad := func() (int64, bool, error) {
		return 0, false, validationf("write validation failed: expected_revision must be a non-negative integer")
	}
	switch x := v.(type) {
	case bool:
		return bad()
	case int:
		if x < 0 {
			return bad()
		}
		return int64(x), true, nil
	case int8:
		if x < 0 {
			return bad()
		}
		return int64(x), true, nil
	case int16:
		if x < 0 {
			return bad()
		}
		return int64(x), true, nil
	case int32:
		if x < 0 {
			return bad()
		}
		return int64(x), true, nil
	case int64:
		if x < 0 {
			return bad()
		}
		return x, true, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || math.Trunc(x) != x || x > 1<<62 {
			return bad()
		}
		return int64(x), true, nil
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f {
			return bad()
		}
		return int64(f), true, nil
	case json.Number:
		raw := x.String()
		if strings.ContainsAny(raw, ".eE") {
			return bad()
		}
		i, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || i < 0 {
			return bad()
		}
		return i, true, nil
	default:
		return bad()
	}
}

func isoOrNow(v any, now time.Time) string {
	if t, ok := parseTimeValue(v); ok {
		return formatISO(t)
	}
	return formatISO(now)
}

// toAnySlice 把 JSON 数组或 Go 切片统一成 []any，保留元素顺序与空数组。
func toAnySlice(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out, true
	case nil:
		return nil, false
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	out := make([]any, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

var legacySyncIDPattern = regexp.MustCompile(`^(tx|acc|cat|tag)_(\d+)_([A-Za-z0-9]+)$`)

// findBySyncID 精确匹配 syncId；未命中时按上游 legacy 形态
// prefix_<index>_<suffix> 在 items 中按下标定位并就地改写 syncId。
func findBySyncID(items []map[string]any, rawID, expectedPrefix string) (int, map[string]any, bool) {
	normalized := strings.TrimSpace(rawID)
	for idx, item := range items {
		if stringValue(item["syncId"]) == normalized {
			return idx, item, true
		}
	}
	m := legacySyncIDPattern.FindStringSubmatch(normalized)
	if m == nil {
		return 0, nil, false
	}
	if expectedPrefix != "" && m[1] != expectedPrefix {
		return 0, nil, false
	}
	index, err := strconv.Atoi(m[2])
	if err != nil || index < 0 || index >= len(items) {
		return 0, nil, false
	}
	items[index]["syncId"] = normalized
	return index, items[index], true
}

// txItemFromProjection 把投影行（camelCase，来自 contract.MergeSpecs）转成
// 写路径使用的交易 item。三态字段：attachments 为 "[]" 时保留空数组（不丢键）。
func txItemFromProjection(row map[string]any) map[string]any {
	item := map[string]any{
		"syncId":            row["syncId"],
		"type":              row["type"],
		"amount":            row["amount"],
		"happenedAt":        row["happenedAt"],
		"excludeFromStats":  row["excludeFromStats"],
		"excludeFromBudget": row["excludeFromBudget"],
	}
	if row["type"] == nil {
		item["type"] = "expense"
	}
	if row["amount"] == nil {
		item["amount"] = 0.0
	}
	for _, k := range []string{"note", "categoryId", "categoryName", "categoryKind",
		"accountId", "accountName", "fromAccountId", "fromAccountName",
		"toAccountId", "toAccountName", "tags", "createdByUserId",
		"updatedByUserId", "currencyCode"} {
		if s, ok := row[k].(string); ok && s != "" {
			item[k] = s
		}
	}
	if v, ok := row["tagIds"]; ok && v != nil {
		if arr, ok := toAnySlice(v); ok && len(arr) > 0 {
			item["tagIds"] = arr
		}
	}
	if v, ok := row["attachments"]; ok && v != nil {
		if arr, ok := toAnySlice(v); ok {
			item["attachments"] = arr
		}
	}
	if n := looseInt(row["txIndex"], 0); n != 0 {
		item["txIndex"] = n
	}
	if v, ok := row["nativeAmount"]; ok && v != nil {
		item["nativeAmount"] = looseFloat(v, 0)
	}
	return item
}

// buildTxCreateItem 按 Web API 的创建语义把请求 payload 规范化为交易记录。
func buildTxCreateItem(payload map[string]any, userID string, now time.Time) (string, map[string]any, error) {
	txType := "expense"
	if raw := payload["tx_type"]; raw != nil {
		if s := stringValue(raw); s != "" {
			txType = s
		}
	}
	if !validTxType(txType) {
		return "", nil, validationf("write validation failed: invalid transaction type")
	}
	txID := newSyncID("tx")
	item := map[string]any{
		"syncId":            txID,
		"type":              txType,
		"amount":            looseFloat(payload["amount"], 0),
		"happenedAt":        isoOrNow(payload["happened_at"], now),
		"excludeFromStats":  looseBool(payload["exclude_from_stats"], false),
		"excludeFromBudget": looseBool(payload["exclude_from_budget"], false),
	}
	if v := payload["currency_code"]; v != nil {
		item["currencyCode"] = strings.ToUpper(stringValue(v))
	}
	if v := payload["native_amount"]; v != nil {
		item["nativeAmount"] = looseFloat(v, 0)
	}
	if v := payload["note"]; v != nil {
		item["note"] = stringValue(v)
	}
	snakeToCamel := []struct{ src, dst string }{
		{"category_name", "categoryName"}, {"category_kind", "categoryKind"}, {"category_id", "categoryId"},
		{"account_name", "accountName"}, {"account_id", "accountId"},
		{"from_account_name", "fromAccountName"}, {"from_account_id", "fromAccountId"},
		{"to_account_name", "toAccountName"}, {"to_account_id", "toAccountId"},
	}
	for _, m := range snakeToCamel {
		if v := payload[m.src]; v != nil {
			item[m.dst] = stringValue(v)
		}
	}
	if normalized := normalizeTxTags(payload["tags"]); normalized != nil {
		item["tags"] = normalized
	}
	if ids, ok := normalizeTagIDs(payload["tag_ids"]); ok && len(ids) > 0 {
		item["tagIds"] = ids
	}
	if atts, ok := toAnySlice(payload["attachments"]); ok {
		item["attachments"] = atts
	}
	item["createdByUserId"] = userID
	item["updatedByUserId"] = userID
	item = normalizeTransactionAccounts(item)
	return txID, item, nil
}

// applyTxUpdate 实现 Web PATCH 的"出现键即写、缺键保留"语义（与同步 merge 相反）。
// 返回新 item 以及本次是否显式清空了 attachments（用于 wire 事件表达清空）。
func applyTxUpdate(prev map[string]any, payload map[string]any, userID string, now time.Time) (map[string]any, bool, error) {
	item := cloneMap(prev)
	if v, ok := payload["tx_type"]; ok {
		s := ""
		if v != nil {
			s = stringValue(v)
		}
		if !validTxType(s) {
			return nil, false, validationf("write validation failed: invalid transaction type")
		}
		item["type"] = s
	}
	if v, ok := payload["amount"]; ok {
		newAmount := looseFloat(v, 0)
		if native, hasNative := item["nativeAmount"]; hasNative && native != nil && payload["native_amount"] == nil {
			oldAmount := looseFloat(item["amount"], 0)
			oldNative := looseFloat(native, 0)
			if newAmount != oldAmount {
				item["nativeAmount"] = rescaleNativeAmount(oldAmount, oldNative, newAmount)
			}
		}
		item["amount"] = newAmount
	}
	if v := payload["native_amount"]; v != nil {
		item["nativeAmount"] = looseFloat(v, 0)
	}
	if v := payload["currency_code"]; v != nil {
		item["currencyCode"] = strings.ToUpper(stringValue(v))
	}
	if _, ok := payload["happened_at"]; ok {
		item["happenedAt"] = isoOrNow(payload["happened_at"], now)
	}
	mapping := []struct{ reqKey, snapshotKey string }{
		{"note", "note"},
		{"category_name", "categoryName"}, {"category_kind", "categoryKind"}, {"category_id", "categoryId"},
		{"account_name", "accountName"}, {"account_id", "accountId"},
		{"from_account_name", "fromAccountName"}, {"from_account_id", "fromAccountId"},
		{"to_account_name", "toAccountName"}, {"to_account_id", "toAccountId"},
	}
	for _, m := range mapping {
		v, ok := payload[m.reqKey]
		if !ok {
			continue
		}
		if v == nil || strings.TrimSpace(stringValue(v)) == "" {
			delete(item, m.snapshotKey)
		} else {
			item[m.snapshotKey] = stringValue(v)
		}
	}
	// tags / tag_ids 成对联动（上游 snapshot_mutator）：任一键出现就同时重算两列，
	// 缺的另一侧按空清空；两侧都缺才保留旧值。wire 由 fullTransactionChange 补齐
	// tags=""、tagIds=[] 表达清空。
	_, hasTags := payload["tags"]
	_, hasTagIDs := payload["tag_ids"]
	if hasTags || hasTagIDs {
		delete(item, "tags")
		delete(item, "tagIds")
		if hasTags {
			if normalized := normalizeTxTags(payload["tags"]); normalized != nil {
				item["tags"] = normalized
			}
		}
		if hasTagIDs {
			if v := payload["tag_ids"]; v != nil {
				if ids, isList := normalizeTagIDs(v); isList && len(ids) > 0 {
					item["tagIds"] = ids
				}
			}
		}
	}
	attachmentsCleared := false
	if v, ok := payload["attachments"]; ok {
		if v == nil {
			delete(item, "attachments")
			attachmentsCleared = true
		} else if atts, isList := toAnySlice(v); isList {
			item["attachments"] = atts
		}
	}
	for _, m := range []struct{ reqKey, snapshotKey string }{
		{"exclude_from_stats", "excludeFromStats"},
		{"exclude_from_budget", "excludeFromBudget"},
	} {
		if v, ok := payload[m.reqKey]; ok && v != nil {
			item[m.snapshotKey] = looseBool(v, false)
		}
	}
	if s, ok := item["createdByUserId"].(string); !ok || strings.TrimSpace(s) == "" {
		item["createdByUserId"] = userID
	}
	item["updatedByUserId"] = userID
	item = normalizeTransactionAccounts(item)
	return item, attachmentsCleared, nil
}

// emitTxUpsert 同事务发一条交易 upsert：事件（wire）+ 投影 + 实体。
func emitTxUpsert(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, syncID string, item, wire map[string]any, deviceID, actorID string, now time.Time) (int64, error) {
	raw, err := encodeWirePayload(wire)
	if err != nil {
		return 0, &UnexpectedError{Err: fmt.Errorf("编码交易变更：%w", err)}
	}
	lid := ledger.ID
	row := store.Change{
		Scope:             store.ScopeLedger,
		ScopeKey:          ledger.ID,
		LedgerID:          &lid,
		UserID:            ledger.UserID,
		EntityType:        "transaction",
		EntitySyncID:      syncID,
		Action:            store.ActionUpsert,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(actorID),
	}
	seq, err := appendChange(ctx, tx, &row)
	if err != nil {
		return 0, err
	}
	if err := upsertProjectionRow(ctx, tx, txProjectionSpec(), ledger.ID, ledger.UserID, seq, syncID, item, now); err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	if err := putEntity(ctx, tx, ledger.ID, "transaction", syncID, wire, false, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

// emitTxDelete 同事务发交易 delete 并删投影 / 标记实体软删。
func emitTxDelete(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, syncID, deviceID, actorID string, now time.Time) (int64, error) {
	gcIDs, err := attach.CollectTxAttachmentFileIDs(ctx, tx, ledger.ID, syncID)
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	raw, err := emptyWirePayload()
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	lid := ledger.ID
	row := store.Change{
		Scope:             store.ScopeLedger,
		ScopeKey:          ledger.ID,
		LedgerID:          &lid,
		UserID:            ledger.UserID,
		EntityType:        "transaction",
		EntitySyncID:      syncID,
		Action:            store.ActionDelete,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(actorID),
	}
	seq, err := appendChange(ctx, tx, &row)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`, ledger.ID, syncID); err != nil {
		return 0, &UnexpectedError{Err: fmt.Errorf("删除交易投影：%w", err)}
	}
	attach.ScheduleLedgerGC(ctx, ledger.ID, gcIDs)
	if err := putEntity(ctx, tx, ledger.ID, "transaction", syncID, map[string]any{}, true, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

// CreateTransaction 处理 POST /write/ledgers/{id}/transactions。
func (e *Engine) CreateTransaction(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       false,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			if err := validateSharedLedgerTxReferences(ctx, tx, ledger, sc.UserID, payload); err != nil {
				return nil, err
			}
			txID, item, err := buildTxCreateItem(payload, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			wire := fullTransactionChange(item)
			seq, err := emitTxUpsert(ctx, tx, ledger, txID, item, wire, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     seq,
				ServerTimestamp: formatISO(now),
				EntityID:        &txID,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*CommitMeta), nil
}

// UpdateTransaction 处理 PATCH /write/ledgers/{id}/transactions/{tx_id}。
// 只读取目标交易投影行（O(1)），不构建整账本快照。
func (e *Engine) UpdateTransaction(ctx context.Context, sc Scope, txID string, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       false,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			row, sourceSeq, found, err := readProjectionPayload(ctx, tx, txProjectionSpec(), ledger.ID, txID)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			if !found {
				return nil, &NotFoundError{Message: "Transaction not found"}
			}
			expected, hasExpected, err := parseExpectedRevision(payload)
			if err != nil {
				return nil, err
			}
			if hasExpected && expected != sourceSeq {
				return nil, &RevisionConflictError{Expected: expected, Current: sourceSeq}
			}
			prev := txItemFromProjection(row)
			if err := validateSharedLedgerTxReferences(ctx, tx, ledger, sc.UserID, payload); err != nil {
				return nil, err
			}
			item, attachmentsCleared, err := applyTxUpdate(prev, payload, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			wire := fullTransactionChange(item)
			if attachmentsCleared {
				// 客户端把缺键读作"保留本地附件"，只有 [] 才表示清空。
				wire["attachments"] = []any{}
			}
			seq, err := emitTxUpsert(ctx, tx, ledger, txID, item, wire, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			id := txID
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     seq,
				ServerTimestamp: formatISO(now),
				EntityID:        &id,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*CommitMeta), nil
}

// DeleteTransaction 处理 DELETE /write/ledgers/{id}/transactions/{tx_id}。
// 仅读/删目标交易，不构建整账本快照。
func (e *Engine) DeleteTransaction(ctx context.Context, sc Scope, txID string, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       false,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			_, sourceSeq, found, err := readProjectionPayload(ctx, tx, txProjectionSpec(), ledger.ID, txID)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			if !found {
				return nil, &NotFoundError{Message: "Transaction not found"}
			}
			expected, hasExpected, err := parseExpectedRevision(payload)
			if err != nil {
				return nil, err
			}
			if hasExpected && expected != sourceSeq {
				return nil, &RevisionConflictError{Expected: expected, Current: sourceSeq}
			}
			seq, err := emitTxDelete(ctx, tx, ledger, txID, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			id := txID
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     seq,
				ServerTimestamp: formatISO(now),
				EntityID:        &id,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*CommitMeta), nil
}

var batchCreateRequiredKeys = []string{
	"base_change_id", "transactions", "auto_ai_tag",
	"extra_tag_name", "attach_image_id", "locale",
}

func parseBaseChangeIDDTO(dto map[string]any, key string) (int64, error) {
	v, ok := dto[key]
	if !ok || v == nil {
		return 0, validationf("write validation failed: %s is required", key)
	}
	switch x := v.(type) {
	case bool:
		return 0, validationf("write validation failed: %s must be a non-negative integer", key)
	case int:
		if x < 0 {
			return 0, validationf("write validation failed: %s must be a non-negative integer", key)
		}
		return int64(x), nil
	case int64:
		if x < 0 {
			return 0, validationf("write validation failed: %s must be a non-negative integer", key)
		}
		return x, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || math.Trunc(x) != x {
			return 0, validationf("write validation failed: %s must be a non-negative integer", key)
		}
		return int64(x), nil
	case json.Number:
		raw := x.String()
		if strings.ContainsAny(raw, ".eE") {
			return 0, validationf("write validation failed: %s must be a non-negative integer", key)
		}
		i, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || i < 0 {
			return 0, validationf("write validation failed: %s must be a non-negative integer", key)
		}
		return i, nil
	default:
		return 0, validationf("write validation failed: %s must be a non-negative integer", key)
	}
}

func asMapSlice(v any) ([]map[string]any, bool) {
	switch x := v.(type) {
	case []map[string]any:
		return x, true
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			out = append(out, m)
		}
		return out, true
	default:
		return nil, false
	}
}

func optionalDTOString(dto map[string]any, key string) (*string, error) {
	v, ok := dto[key]
	if !ok {
		return nil, validationf("write validation failed: %s is required", key)
	}
	if v == nil {
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, validationf("write validation failed: %s must be a string or null", key)
	}
	return &s, nil
}

type batchCreateReqDTO struct {
	baseChangeID int64
	items        []map[string]any
	autoAITag    bool
	extraTagName *string
	attachImage  *string
	locale       string
}

// parseBatchCreateDTO 校验完整请求 DTO（req.model_dump(mode="json")）。
// 不接受不含默认键的残缺 map，避免指纹键名/形状偏离上游。
func parseBatchCreateDTO(dto map[string]any) (*batchCreateReqDTO, error) {
	if dto == nil {
		return nil, validationf("write validation failed: request DTO is required")
	}
	for _, k := range batchCreateRequiredKeys {
		if _, ok := dto[k]; !ok {
			return nil, validationf("write validation failed: request DTO missing key %s", k)
		}
	}
	out := &batchCreateReqDTO{}
	var err error
	if out.baseChangeID, err = parseBaseChangeIDDTO(dto, "base_change_id"); err != nil {
		return nil, err
	}
	items, ok := asMapSlice(dto["transactions"])
	if !ok {
		return nil, validationf("write validation failed: transactions must be a list of objects")
	}
	if len(items) < 1 || len(items) > MaxBatchCreateTransactions {
		return nil, validationf("write validation failed: transactions count must be 1..%d", MaxBatchCreateTransactions)
	}
	out.items = items
	autoAI, ok := dto["auto_ai_tag"].(bool)
	if !ok {
		return nil, validationf("write validation failed: auto_ai_tag must be a boolean")
	}
	out.autoAITag = autoAI
	if out.extraTagName, err = optionalDTOString(dto, "extra_tag_name"); err != nil {
		return nil, err
	}
	if out.attachImage, err = optionalDTOString(dto, "attach_image_id"); err != nil {
		return nil, err
	}
	locale, ok := dto["locale"].(string)
	if !ok {
		return nil, validationf("write validation failed: locale must be a string")
	}
	out.locale = locale
	return out, nil
}

// BatchCreateTransactions 处理 POST .../transactions/batch（1..50 条）。
// in 是完整的请求 DTO（req.model_dump(mode="json")）：指纹与执行共用同一份
// 键名/形状，不合成 auto_tags 之类的自造键。
func (e *Engine) BatchCreateTransactions(ctx context.Context, sc Scope, in map[string]any) (*BatchCreateResult, error) {
	dto, err := parseBatchCreateDTO(in)
	if err != nil {
		return nil, err
	}
	sc.BaseChangeID = dto.baseChangeID
	sc.FingerprintPayload = nil
	attachImageID := ""
	if dto.attachImage != nil {
		attachImageID = strings.TrimSpace(*dto.attachImage)
	}
	var (
		imageLease string
		imageData  []byte
		imageMime  string
		imageOK    bool
	)
	if attachImageID != "" && e.imageCache != nil && e.attachmentResolver != nil {
		imageData, imageMime, imageLease, imageOK = e.imageCache.ReserveImage(sc.UserID, attachImageID)
	}
	imageCommitted := false
	if imageOK {
		defer func() {
			if !imageCommitted {
				e.imageCache.ReleaseImage(imageLease)
			}
		}()
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          in,
		strictBase:       true,
		newResult:        func() replayable { return &BatchCreateResult{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			var attachmentID *string
			var attachmentDict map[string]any
			if attachImageID != "" {
				attached := false
				if imageOK && e.attachmentResolver != nil {
					id, err := e.attachmentResolver.ResolveImageToAttachment(ctx, tx, ledger.ID, sc.UserID, attachImageID, imageMime, imageData)
					if err != nil {
						return nil, &UnexpectedError{Err: fmt.Errorf("落盘图片附件：%w", err)}
					}
					if id != "" {
						attachmentID = &id
						attached = true
						var fileName, mime sql.NullString
						var sha string
						var size int64
						if err := tx.QueryRowContext(ctx, `
									SELECT file_name, mime_type, sha256, size_bytes
									FROM attachment_files WHERE id = ?`, id).Scan(&fileName, &mime, &sha, &size); err != nil {
							return nil, &UnexpectedError{Err: fmt.Errorf("读图片附件元数据：%w", err)}
						}
						displayName := "screenshot.jpg"
						if fileName.Valid && fileName.String != "" {
							displayName = fileName.String
						}
						var mimeVal any
						if mime.Valid {
							mimeVal = mime.String
						}
						attachmentDict = map[string]any{
							"cloudFileId": id,
							"fileName":    displayName,
							"mimeType":    mimeVal,
							"sha256":      sha,
							"sizeBytes":   size,
						}
					}
				}
				if !attached {
					// 上游语义：未命中/过期/用户不匹配仅 warning + attachment_id=null。
					logger := e.logger
					if logger == nil {
						logger = loggingring.Named(slog.Default(), loggingring.NameWrite)
					}
					logger.Warn("tx.batch image_id not found / expired / user_id mismatch", "image_id", attachImageID)
				}
			}
			created := make([]string, 0, len(dto.items))
			autoTagNames := make([]string, 0, 2)
			if dto.autoAITag {
				aiName, err := resolveAITagNameTx(ctx, tx, sc.UserID, dto.locale)
				if err != nil {
					return nil, err
				}
				autoTagNames = append(autoTagNames, aiName)
			}
			if dto.extraTagName != nil {
				if name := strings.TrimSpace(*dto.extraTagName); name != "" {
					autoTagNames = append(autoTagNames, name)
				}
			}
			mapping, err := ensureTagsForBatch(ctx, tx, ledger, sc.UserID, sc.DeviceID, dto.items, autoTagNames, now)
			if err != nil {
				return nil, err
			}
			var newChangeID int64
			for itemIndex, rawItem := range dto.items {
				payload := cloneMap(rawItem)
				merged := collectBatchTagNames(rawItem, autoTagNames)
				if len(merged) > 0 {
					payload["tags"] = merged
					ids := make([]string, 0, len(merged))
					for _, name := range merged {
						if id, ok := mapping[name]; ok && id != "" {
							ids = append(ids, id)
						}
					}
					if len(ids) > 0 {
						payload["tag_ids"] = ids
					}
				}
				if rawAtts, hasAtts := rawItem["attachments"]; hasAtts && rawAtts != nil {
					resolved, err := resolveTransactionAttachments(ctx, tx, ledger.ID, rawAtts)
					if err != nil {
						return nil, &BatchItemError{Index: itemIndex, Err: err}
					}
					payload["attachments"] = resolved
				} else if attachmentDict != nil {
					payload["attachments"] = []any{attachmentDict}
				}
				txID, item, err := buildTxCreateItem(payload, sc.UserID, now)
				if err != nil {
					return nil, &BatchItemError{Index: itemIndex, Err: err}
				}
				seq, err := emitTxUpsert(ctx, tx, ledger, txID, item, fullTransactionChange(item), sc.DeviceID, sc.UserID, now)
				if err != nil {
					return nil, err
				}
				created = append(created, txID)
				if seq > newChangeID {
					newChangeID = seq
				}
			}
			if newChangeID == 0 {
				newChangeID, err = latestLedgerChangeID(ctx, tx, ledger.ID)
				if err != nil {
					return nil, err
				}
			}
			return &BatchCreateResult{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     newChangeID,
				ServerTimestamp: formatISO(now),
				CreatedSyncIDs:  created,
				AttachmentID:    attachmentID,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if imageOK {
		imageCommitted = e.imageCache.CommitImage(imageLease)
		if !imageCommitted {
			// 长事务期间缓存条目可能已被 TTL 回收；交易与附件已经提交，
			// 不能因为缓存已经不存在而让请求失败。
			logger := e.logger
			if logger == nil {
				logger = loggingring.Named(slog.Default(), loggingring.NameWrite)
			}
			logger.Warn("tx.batch image lease committed after cache expiry", "image_id", attachImageID)
		}
	}
	return res.(*BatchCreateResult), nil
}

var batchDeleteRequiredKeys = []string{"tx_ids", "base_change_id"}

type batchDeleteReqDTO struct {
	baseChangeID int64
	txIDs        []string
}

// parseBatchDeleteDTO 校验完整请求 DTO（模型 dump 后的 tx_ids + base_change_id）。
func parseBatchDeleteDTO(dto map[string]any) (*batchDeleteReqDTO, error) {
	if dto == nil {
		return nil, validationf("write validation failed: request DTO is required")
	}
	for _, k := range batchDeleteRequiredKeys {
		if _, ok := dto[k]; !ok {
			return nil, validationf("write validation failed: request DTO missing key %s", k)
		}
	}
	out := &batchDeleteReqDTO{}
	var err error
	if out.baseChangeID, err = parseBaseChangeIDDTO(dto, "base_change_id"); err != nil {
		return nil, err
	}
	raw, ok := dto["tx_ids"]
	if !ok {
		return nil, validationf("write validation failed: tx_ids is required")
	}
	switch x := raw.(type) {
	case []string:
		out.txIDs = append([]string(nil), x...)
	case []any:
		out.txIDs = make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, validationf("write validation failed: tx_ids items must be strings")
			}
			out.txIDs = append(out.txIDs, s)
		}
	default:
		return nil, validationf("write validation failed: tx_ids must be a list of strings")
	}
	if len(out.txIDs) < 1 || len(out.txIDs) > MaxBatchDeleteTransactions {
		return nil, validationf("write validation failed: tx_ids count must be 1..%d", MaxBatchDeleteTransactions)
	}
	return out, nil
}

// BatchDeleteTransactions 处理 POST .../transactions/batch/delete（1..200 条，去重保序）。
// in 是完整请求 DTO（含 tx_ids 与 base_change_id）。单条不存在记 failed[not_found]；
// createdByUserId 非空且不等于当前用户记 failed[permission_denied] 并跳过；
// 不跑 strict base 校验。
func (e *Engine) BatchDeleteTransactions(ctx context.Context, sc Scope, in map[string]any) (*BatchDeleteResult, error) {
	dto, err := parseBatchDeleteDTO(in)
	if err != nil {
		return nil, err
	}
	sc.BaseChangeID = dto.baseChangeID
	sc.FingerprintPayload = nil
	unique := make([]string, 0, len(dto.txIDs))
	seen := map[string]bool{}
	for _, id := range dto.txIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          in,
		strictBase:       false,
		newResult:        func() replayable { return &BatchDeleteResult{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			deletedIDs := make([]string, 0, len(unique))
			failed := make([]BatchFailure, 0)
			var newChangeID int64
			exact, err := loadBatchDeleteExact(ctx, tx, ledger.ID, unique)
			if err != nil {
				return nil, err
			}
			deletedActual := make(map[string]bool, len(unique))
			for _, txID := range unique {
				lookupID := strings.TrimSpace(txID)
				actualID, creator, found := "", "", false
				if !deletedActual[lookupID] {
					if c, ok := exact[lookupID]; ok {
						actualID, creator, found = lookupID, c, true
					}
				}
				if !found {
					actualID, creator, found, err = loadBatchDeleteLegacyTarget(ctx, tx, ledger.ID, txID)
					if err != nil {
						return nil, err
					}
				}
				if !found {
					failed = append(failed, BatchFailure{
						TxID:    txID,
						Reason:  "not_found",
						Message: "transaction not in ledger",
					})
					continue
				}
				if creator != "" && creator != sc.UserID {
					failed = append(failed, BatchFailure{
						TxID:    txID,
						Reason:  "permission_denied",
						Message: "write role forbidden: entity owner mismatch",
					})
					continue
				}
				seq, err := emitTxDelete(ctx, tx, ledger, actualID, sc.DeviceID, sc.UserID, now)
				if err != nil {
					return nil, err
				}
				deletedIDs = append(deletedIDs, txID)
				deletedActual[actualID] = true
				if seq > newChangeID {
					newChangeID = seq
				}
			}
			if newChangeID == 0 {
				var err error
				newChangeID, err = latestLedgerChangeID(ctx, tx, ledger.ID)
				if err != nil {
					return nil, err
				}
			}
			return &BatchDeleteResult{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     newChangeID,
				ServerTimestamp: formatISO(now),
				DeletedTxIDs:    deletedIDs,
				Failed:          failed,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*BatchDeleteResult), nil
}

// loadBatchDeleteExact 只取本次请求的精确 sync_id 命中集合（最多 200 个）。
func loadBatchDeleteExact(ctx context.Context, tx *sql.Tx, ledgerID string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, ledgerID)
	for _, id := range ids {
		args = append(args, strings.TrimSpace(id))
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, created_by_user_id FROM read_tx_projection
		WHERE ledger_id = ? AND sync_id IN (`+sqlPlaceholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("查批量删除交易：%w", err)}
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var creator sql.NullString
		if err := rows.Scan(&id, &creator); err != nil {
			return nil, &UnexpectedError{Err: err}
		}
		out[id] = strings.TrimSpace(creator.String)
	}
	if err := rows.Err(); err != nil {
		return nil, &UnexpectedError{Err: err}
	}
	return out, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// loadBatchDeleteLegacyTarget 仅在请求 ID 未精确命中且形如 tx_<index>_<suffix> 时，
// 按 snapshot 顺序用 SQL OFFSET 定位当前剩余交易中的目标行，避免载入整账本。
func loadBatchDeleteLegacyTarget(ctx context.Context, tx *sql.Tx, ledgerID, rawID string) (string, string, bool, error) {
	normalized := strings.TrimSpace(rawID)
	m := legacySyncIDPattern.FindStringSubmatch(normalized)
	if m == nil || m[1] != "tx" {
		return "", "", false, nil
	}
	index, err := strconv.Atoi(m[2])
	if err != nil || index < 0 {
		return "", "", false, nil
	}
	var (
		actualID string
		creator  sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT sync_id, created_by_user_id FROM read_tx_projection
		WHERE ledger_id = ?
		ORDER BY happened_at DESC, tx_index DESC, sync_id ASC
		LIMIT 1 OFFSET ?`, ledgerID, index).Scan(&actualID, &creator)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, &UnexpectedError{Err: fmt.Errorf("定位 legacy 批量删除交易：%w", err)}
	}
	return actualID, strings.TrimSpace(creator.String), true, nil
}

var _ = errors.Is
