package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/store"
)

func userEntitySpec(entity string) contract.MergeSpec {
	spec, _ := contract.MergeSpecFor(store.ScopeUser, entity)
	return spec
}

func ledgerEntitySpec(entity string) contract.MergeSpec {
	spec, _ := contract.MergeSpecFor(store.ScopeLedger, entity)
	return spec
}

func accountProjectionSpec() contract.MergeSpec  { return userEntitySpec("account") }
func categoryProjectionSpec() contract.MergeSpec { return userEntitySpec("category") }
func budgetProjectionSpec() contract.MergeSpec   { return ledgerEntitySpec("budget") }

// loadSpecRows 读取用户级或账本级表的全部投影行。
func loadSpecRows(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey string) ([]map[string]any, error) {
	var out []map[string]any
	err := querySpecRows(ctx, tx, spec, scopeKey, "", nil, func(row map[string]any) error {
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// querySpecRows 按 scope + 可选附加条件流式读取投影行，逐行转换后交给回调。
func querySpecRows(
	ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, extraWhere string, extraArgs []any,
	fn func(map[string]any) error,
) error {
	scopeCol := "user_id"
	if spec.Scope == store.ScopeLedger {
		scopeCol = "ledger_id"
	}
	cols := make([]string, 0, len(spec.Fields))
	for _, f := range spec.Fields {
		cols = append(cols, f.Column)
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s = ?%s", strings.Join(cols, ", "), spec.Table, scopeCol, extraWhere)
	args := make([]any, 0, 1+len(extraArgs))
	args = append(args, scopeKey)
	args = append(args, extraArgs...)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return &UnexpectedError{Err: fmt.Errorf("读投影 %s：%w", spec.Table, err)}
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return &UnexpectedError{Err: fmt.Errorf("扫描投影 %s：%w", spec.Table, err)}
		}
		row := make(map[string]any, len(spec.Fields))
		for i, f := range spec.Fields {
			row[f.Key] = columnToPayload(f.Column, f.Transform, vals[i])
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return &UnexpectedError{Err: fmt.Errorf("遍历投影 %s：%w", spec.Table, err)}
	}
	return nil
}

func specScopeColumn(spec contract.MergeSpec) string {
	if spec.Scope == store.ScopeLedger {
		return "ledger_id"
	}
	return "user_id"
}

// readProjectionRowByOffset 按投影表主键顺序取第 offset 行（legacy syncId 下标回退）。
func readProjectionRowByOffset(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey string, offset int) (map[string]any, bool, error) {
	cols := make([]string, 0, len(spec.Fields))
	for _, f := range spec.Fields {
		cols = append(cols, f.Column)
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s = ? ORDER BY sync_id ASC LIMIT 1 OFFSET ?",
		strings.Join(cols, ", "), spec.Table, specScopeColumn(spec))
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	err := tx.QueryRowContext(ctx, query, scopeKey, offset).Scan(ptrs...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, &UnexpectedError{Err: fmt.Errorf("按序号读投影 %s：%w", spec.Table, err)}
	}
	row := make(map[string]any, len(spec.Fields))
	for i, f := range spec.Fields {
		row[f.Key] = columnToPayload(f.Column, f.Transform, vals[i])
	}
	return row, true, nil
}

// loadEntityForMutation 先按精确 sync_id 单查；未命中且符合 legacy 形态时，
// 才按主键顺序用 OFFSET 定位对应行并完成 legacy sync_id 迁移。
func loadEntityForMutation(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, rawID, prefix string) (map[string]any, bool, error) {
	normalized := strings.TrimSpace(rawID)
	row, _, found, err := readProjectionPayload(ctx, tx, spec, scopeKey, normalized)
	if err != nil {
		return nil, false, &UnexpectedError{Err: err}
	}
	if found {
		return row, true, nil
	}
	m := legacySyncIDPattern.FindStringSubmatch(normalized)
	if m == nil || (prefix != "" && m[1] != prefix) {
		return nil, false, nil
	}
	index, err := strconv.Atoi(m[2])
	if err != nil || index < 0 {
		return nil, false, nil
	}
	row, found, err = readProjectionRowByOffset(ctx, tx, spec, scopeKey, index)
	if err != nil || !found {
		return nil, false, err
	}
	actualID := stringValue(row["syncId"])
	if err := adoptLegacyEntitySyncID(ctx, tx, spec.Table, specScopeColumn(spec), scopeKey, spec.Entity, actualID, normalized); err != nil {
		return nil, false, err
	}
	row["syncId"] = normalized
	return row, true, nil
}

func accountNameDuplicate(ctx context.Context, tx *sql.Tx, userID, name, excludeSyncID string) (bool, error) {
	want := strings.ToLower(strings.TrimSpace(name))
	var one int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM user_account_projection
		WHERE user_id = ? AND sync_id <> ?
		  AND LOWER(TRIM(name, char(32, 9, 10, 13))) = ?
		LIMIT 1`, userID, excludeSyncID, want).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, &UnexpectedError{Err: fmt.Errorf("查账户重名：%w", err)}
	}
	return true, nil
}

func categoryNameKindDuplicate(ctx context.Context, tx *sql.Tx, userID, name, kind, excludeSyncID string) (bool, error) {
	want := strings.ToLower(strings.TrimSpace(name))
	var one int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM user_category_projection
		WHERE user_id = ? AND sync_id <> ?
		  AND TRIM(COALESCE(kind, ''), char(32, 9, 10, 13)) = ?
		  AND LOWER(TRIM(COALESCE(name, ''), char(32, 9, 10, 13))) = ?
		LIMIT 1`, userID, excludeSyncID, kind, want).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, &UnexpectedError{Err: fmt.Errorf("查分类重名：%w", err)}
	}
	return true, nil
}

// categoryParentCandidate 复刻旧全表候选过滤：同类、顶级（level 为 1/nil）、无父字段、非自身。
func categoryParentCandidate(row map[string]any, selfID, kind string) bool {
	if row == nil || stringValue(row["syncId"]) == selfID {
		return false
	}
	if categoryRowKind(row) != kind || !categoryLevelIsOne(row["level"]) {
		return false
	}
	if pid, _ := trimString(row["parentSyncId"]); pid != "" {
		return false
	}
	if pn, _ := trimString(row["parentName"]); pn != "" {
		return false
	}
	return true
}

// findCategoryParentSQL 返回匹配的父分类与匹配数（用于显式父级的唯一性校验）。
func findCategoryParentSQL(ctx context.Context, tx *sql.Tx, userID, selfID, kind, parentID, parentName string) (map[string]any, int, error) {
	spec := categoryProjectionSpec()
	if parentID != "" {
		row, _, found, err := readProjectionPayload(ctx, tx, spec, userID, parentID)
		if err != nil {
			return nil, 0, &UnexpectedError{Err: err}
		}
		if !found || !categoryParentCandidate(row, selfID, kind) {
			return nil, 0, nil
		}
		return row, 1, nil
	}
	if parentName == "" {
		return nil, 0, nil
	}
	var (
		match map[string]any
		count int
	)
	err := querySpecRows(ctx, tx, spec, userID, " AND TRIM(COALESCE(kind, ''), char(32, 9, 10, 13)) = ?", []any{kind}, func(row map[string]any) error {
		if !categoryParentCandidate(row, selfID, kind) {
			return nil
		}
		if categoryRowName(row) != parentName {
			return nil
		}
		count++
		if count == 1 {
			match = row
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return match, count, nil
}

func categoryChildrenSQL(ctx context.Context, tx *sql.Tx, userID string, category map[string]any) ([]map[string]any, error) {
	var children []map[string]any
	err := querySpecRows(ctx, tx, categoryProjectionSpec(), userID, "", nil, func(row map[string]any) error {
		if categoryIsChild(row, category) {
			children = append(children, row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return children, nil
}

// setCategoryParentSQL 是实体写入路径的父分类解析：候选只按同类索引流式查询，
// 不构造整表 map；语义与 setCategoryParent 相同（后者保留供导入快照校验复用）。
func setCategoryParentSQL(ctx context.Context, tx *sql.Tx, userID string, category, payload map[string]any, creating bool) error {
	explicit := creating
	if _, ok := payload["parent_sync_id"]; ok {
		explicit = true
	}
	if _, ok := payload["parent_name"]; ok {
		explicit = true
	}
	parentID, _ := trimString(category["parentSyncId"])
	parentName, _ := trimString(category["parentName"])
	if raw, has := payload["parent_sync_id"]; has {
		pid, _ := trimString(raw)
		if pid != "" {
			parentID = pid
			parentName = ""
		} else {
			parentID = ""
			if nm, ok := payload["parent_name"]; ok {
				parentName, _ = trimString(nm)
			} else {
				parentName = ""
			}
		}
	} else if raw, has := payload["parent_name"]; has {
		newName, _ := trimString(raw)
		if newName != parentName {
			parentID = ""
		}
		parentName = newName
	}
	kind := categoryRowKind(category)
	selfID := stringValue(category["syncId"])
	if parentID != "" || parentName != "" {
		match, count, err := findCategoryParentSQL(ctx, tx, userID, selfID, kind, parentID, parentName)
		if err != nil {
			return err
		}
		if count != 1 {
			if explicit {
				return validationf("write validation failed: invalid category parent")
			}
			return nil
		}
		if n, ok := intValue(payload["level"]); ok && n == 1 {
			return validationf("write validation failed: top-level category cannot have a parent")
		}
		category["parentSyncId"] = stringValue(match["syncId"])
		category["parentName"] = categoryRowName(match)
		category["level"] = int64(2)
	} else if explicit {
		if n, ok := intValue(category["level"]); ok && n == 2 {
			return validationf("write validation failed: child category requires a parent")
		}
		category["parentSyncId"] = nil
		category["parentName"] = nil
	}
	return nil
}

func emitUserEntityUpsert(ctx context.Context, tx *sql.Tx, userID, entityType, syncID string, payload map[string]any, deviceID string, now time.Time) (int64, error) {
	return emitUserEntityUpsertWire(ctx, tx, userID, entityType, syncID, payload, payload, deviceID, now)
}

// emitUserEntityUpsertWire 允许投影 payload 与 wire 事件分离（update 事件剔除 nil 可选键）。
func emitUserEntityUpsertWire(ctx context.Context, tx *sql.Tx, userID, entityType, syncID string, item, wire map[string]any, deviceID string, now time.Time) (int64, error) {
	raw, err := encodeWirePayload(wire)
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	seq, err := appendChange(ctx, tx, &store.Change{
		Scope:             store.ScopeUser,
		ScopeKey:          userID,
		UserID:            userID,
		EntityType:        entityType,
		EntitySyncID:      syncID,
		Action:            store.ActionUpsert,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(userID),
	})
	if err != nil {
		return 0, err
	}
	spec := userEntitySpec(entityType)
	if err := upsertProjectionRow(ctx, tx, spec, userID, userID, seq, syncID, item, now); err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	if err := putEntity(ctx, tx, userID, entityType, syncID, wire, false, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

func emitUserEntityDelete(ctx context.Context, tx *sql.Tx, userID, entityType, syncID, deviceID string, now time.Time) (int64, error) {
	var gcIcons []string
	if entityType == "category" {
		var err error
		gcIcons, err = attach.CollectCategoryIconFileIDs(ctx, tx, userID, syncID)
		if err != nil {
			return 0, &UnexpectedError{Err: err}
		}
	}
	raw, err := emptyWirePayload()
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	seq, err := appendChange(ctx, tx, &store.Change{
		Scope:             store.ScopeUser,
		ScopeKey:          userID,
		UserID:            userID,
		EntityType:        entityType,
		EntitySyncID:      syncID,
		Action:            store.ActionDelete,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(userID),
	})
	if err != nil {
		return 0, err
	}
	table := userEntitySpec(entityType).Table
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE user_id = ? AND sync_id = ?`, userID, syncID); err != nil {
		return 0, &UnexpectedError{Err: fmt.Errorf("删除投影 %s/%s：%w", table, syncID, err)}
	}
	if entityType == "category" && len(gcIcons) > 0 {
		attach.ScheduleUserGC(ctx, userID, gcIcons)
	}
	if err := putEntity(ctx, tx, userID, entityType, syncID, map[string]any{}, true, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

func emitLedgerEntityUpsert(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, entityType, syncID string, payload map[string]any, deviceID, actorID string, now time.Time) (int64, error) {
	return emitLedgerEntityUpsertWire(ctx, tx, ledger, entityType, syncID, payload, payload, deviceID, actorID, now)
}

// emitLedgerEntityUpsertWire 允许投影 payload 与 wire 事件分离（budget update 剔除 nil）。
func emitLedgerEntityUpsertWire(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, entityType, syncID string, item, wire map[string]any, deviceID, actorID string, now time.Time) (int64, error) {
	raw, err := encodeWirePayload(wire)
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	lid := ledger.ID
	seq, err := appendChange(ctx, tx, &store.Change{
		Scope:             store.ScopeLedger,
		ScopeKey:          ledger.ID,
		LedgerID:          &lid,
		UserID:            ledger.UserID,
		EntityType:        entityType,
		EntitySyncID:      syncID,
		Action:            store.ActionUpsert,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(actorID),
	})
	if err != nil {
		return 0, err
	}
	spec := ledgerEntitySpec(entityType)
	if err := upsertProjectionRow(ctx, tx, spec, ledger.ID, ledger.UserID, seq, syncID, item, now); err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	if err := putEntity(ctx, tx, ledger.ID, entityType, syncID, wire, false, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

func emitLedgerEntityDelete(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, entityType, syncID, deviceID, actorID string, now time.Time) (int64, error) {
	lid := ledger.ID
	raw, err := emptyWirePayload()
	if err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	seq, err := appendChange(ctx, tx, &store.Change{
		Scope:             store.ScopeLedger,
		ScopeKey:          ledger.ID,
		LedgerID:          &lid,
		UserID:            ledger.UserID,
		EntityType:        entityType,
		EntitySyncID:      syncID,
		Action:            store.ActionDelete,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(actorID),
	})
	if err != nil {
		return 0, err
	}
	table := ledgerEntitySpec(entityType).Table
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE ledger_id = ? AND sync_id = ?`, ledger.ID, syncID); err != nil {
		return 0, &UnexpectedError{Err: fmt.Errorf("删除投影 %s/%s：%w", table, syncID, err)}
	}
	if err := putEntity(ctx, tx, ledger.ID, entityType, syncID, map[string]any{}, true, seq, now, deviceID); err != nil {
		return 0, err
	}
	return seq, nil
}

func markActor(item map[string]any, userID string, create bool) {
	if create {
		item["createdByUserId"] = userID
	} else if s, ok := item["createdByUserId"].(string); !ok || strings.TrimSpace(s) == "" {
		item["createdByUserId"] = userID
	}
	item["updatedByUserId"] = userID
}

func optionalSnapString(v any) any {
	if v == nil {
		return nil
	}
	s := strings.TrimSpace(stringValue(v))
	if s == "" {
		return nil
	}
	return s
}

func optionalSnapFloat(v any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case bool:
		return nil
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return nil
		}
		return f
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return f
	default:
		return nil
	}
}

func optionalSnapInt(v any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case bool:
		return nil
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return int64(x)
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return int64(f)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
		return nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil
		}
		return i
	default:
		return nil
	}
}

func intValue(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case bool:
		return 0, false
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, false
		}
		return int64(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		return int64(f), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil && math.Trunc(f) == f {
			return int64(f), true
		}
		return 0, false
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func snapshotOptionalBool(v any) bool {
	if v == nil {
		return false
	}
	return looseBool(v, false)
}

// ============================================================================
// 账户
// ============================================================================

func applyAccountOptionalFields(account, payload map[string]any) {
	for _, m := range []struct{ reqKey, snapKey, kind string }{
		{"note", "note", "str"},
		{"credit_limit", "creditLimit", "float"},
		{"billing_day", "billingDay", "int"},
		{"payment_due_day", "paymentDueDay", "int"},
		{"billing_day_rule", "billingDayRule", "str"},
		{"bank_name", "bankName", "str"},
		{"card_last_four", "cardLastFour", "str"},
		{"hidden", "hidden", "bool"},
		{"exclude_from_total", "excludeFromTotal", "bool"},
	} {
		raw, ok := payload[m.reqKey]
		if !ok {
			continue
		}
		switch m.kind {
		case "float":
			account[m.snapKey] = optionalSnapFloat(raw)
		case "int":
			account[m.snapKey] = optionalSnapInt(raw)
		case "bool":
			account[m.snapKey] = snapshotOptionalBool(raw)
		default:
			account[m.snapKey] = optionalSnapString(raw)
		}
	}
}

func validateAccountNameUnique(rows []map[string]any, name, excludeSyncID string) error {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, row := range rows {
		id, _ := row["syncId"].(string)
		if id == excludeSyncID {
			continue
		}
		existing, _ := row["name"].(string)
		if strings.ToLower(strings.TrimSpace(existing)) == want {
			return validationf("write validation failed: duplicated account name")
		}
	}
	return nil
}

// adoptLegacyEntitySyncID 在 legacy syncId 回退命中后把投影行改写到新 ID，
// 避免同一实体残留两行；旧 entity 行一并清除。
func adoptLegacyEntitySyncID(ctx context.Context, tx *sql.Tx, table, scopeCol, scopeKey, entityType, oldID, newID string) error {
	if oldID == "" || oldID == newID {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET sync_id = ? WHERE `+scopeCol+` = ? AND sync_id = ?`,
		newID, scopeKey, oldID); err != nil {
		return &UnexpectedError{Err: fmt.Errorf("迁移 legacy sync_id：%w", err)}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entity WHERE scope_key = ? AND entity_type = ? AND sync_id = ?`,
		scopeKey, entityType, oldID); err != nil {
		return &UnexpectedError{Err: fmt.Errorf("清理 legacy 实体：%w", err)}
	}
	return nil
}

func buildAccountFields(item map[string]any, payload map[string]any, create bool) error {
	if v, ok := payload["name"]; ok || create {
		name, _ := trimString(v)
		if name == "" {
			return validationf("write validation failed: name is required")
		}
		item["name"] = name
	}
	if v, ok := payload["account_type"]; ok {
		newType := ""
		if v != nil {
			newType, _ = trimString(v)
		}
		oldType, _ := trimString(item["type"])
		if oldType != "" && isLiabilityAccountType(oldType) != isLiabilityAccountType(newType) {
			return validationf("write validation failed: cannot switch between asset and liability account types")
		}
		if newType == "" {
			item["type"] = nil
		} else {
			item["type"] = newType
		}
	}
	if v, ok := payload["currency"]; ok {
		if v == nil {
			item["currency"] = nil
		} else if s := strings.ToUpper(strings.TrimSpace(stringValue(v))); s == "" {
			item["currency"] = nil
		} else {
			item["currency"] = s
		}
	}
	if v, ok := payload["initial_balance"]; ok || create {
		item["initialBalance"] = looseFloat(v, 0)
	}
	applyAccountOptionalFields(item, payload)
	return nil
}

func isLiabilityAccountType(accountType string) bool {
	return accountType == "credit_card" || accountType == "loan"
}

// renameCascadeAccount 刷新该用户所有账本中冗余存储的名称，并返回当前账本
// 受影响的交易引用，供重新发射事件使用。
func renameCascadeAccount(ctx context.Context, tx *sql.Tx, userID, ledgerID, accountID, oldName, newName string) ([]txRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ledger_id, sync_id, user_id FROM read_tx_projection
		WHERE user_id = ? AND ledger_id = ? AND (
			account_sync_id = ? OR from_account_sync_id = ? OR to_account_sync_id = ?
			OR account_name = ? OR from_account_name = ? OR to_account_name = ?
		) ORDER BY ledger_id, sync_id`,
		userID, ledgerID, accountID, accountID, accountID, oldName, oldName, oldName)
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("查账户改名引用：%w", err)}
	}
	var refs []txRef
	for rows.Next() {
		var ref txRef
		if err := rows.Scan(&ref.ledgerID, &ref.syncID, &ref.userID); err != nil {
			_ = rows.Close()
			return nil, &UnexpectedError{Err: err}
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, &UnexpectedError{Err: err}
	}
	_ = rows.Close()
	for _, stmt := range []string{
		`UPDATE read_tx_projection SET account_name = ?
		 WHERE user_id = ? AND (account_sync_id = ? OR account_name = ?)`,
		`UPDATE read_tx_projection SET from_account_name = ?
		 WHERE user_id = ? AND (from_account_sync_id = ? OR from_account_name = ?)`,
		`UPDATE read_tx_projection SET to_account_name = ?
		 WHERE user_id = ? AND (to_account_sync_id = ? OR to_account_name = ?)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, newName, userID, accountID, oldName); err != nil {
			return nil, &UnexpectedError{Err: fmt.Errorf("账户改名级联：%w", err)}
		}
	}
	return refs, nil
}

// CreateAccount 创建账户并返回提交元数据。
func (e *Engine) CreateAccount(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			name, _ := trimString(payload["name"])
			if name == "" {
				return nil, validationf("write validation failed: name is required")
			}
			if n := len([]rune(name)); n > 255 {
				return nil, validationf("write validation failed: name is too long")
			}
			dup, err := accountNameDuplicate(ctx, tx, sc.UserID, name, "")
			if err != nil {
				return nil, err
			}
			if dup {
				return nil, validationf("write validation failed: duplicated account name")
			}
			accountID := newSyncID("acc")
			item := map[string]any{"syncId": accountID}
			if err := buildAccountFields(item, payload, true); err != nil {
				return nil, err
			}
			markActor(item, sc.UserID, true)
			seq, err := emitUserEntityUpsert(ctx, tx, sc.UserID, "account", accountID, item, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			id := accountID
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

// UpdateAccount 更新账户并返回提交元数据。
func (e *Engine) UpdateAccount(ctx context.Context, sc Scope, accountID string, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			item, found, err := loadEntityForMutation(ctx, tx, accountProjectionSpec(), sc.UserID, accountID, "acc")
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			oldName, _ := trimString(item["name"])
			if v, ok := payload["name"]; ok {
				name, _ := trimString(v)
				if name == "" {
					return nil, validationf("write validation failed: name is required")
				}
				if n := len([]rune(name)); n > 255 {
					return nil, validationf("write validation failed: name is too long")
				}
				dup, err := accountNameDuplicate(ctx, tx, sc.UserID, name, accountID)
				if err != nil {
					return nil, err
				}
				if dup {
					return nil, validationf("write validation failed: duplicated account name")
				}
			}
			if err := buildAccountFields(item, payload, false); err != nil {
				return nil, err
			}
			markActor(item, sc.UserID, false)
			newName, _ := trimString(item["name"])
			var affected []txRef
			if oldName != "" && newName != "" && oldName != newName {
				affected, err = renameCascadeAccount(ctx, tx, sc.UserID, ledger.ID, accountID, oldName, newName)
				if err != nil {
					return nil, err
				}
			}
			seq, err := emitUserEntityUpsertWire(ctx, tx, sc.UserID, "account", accountID, item, nonNilWire(item), sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			newSeq, err := reemitTransactions(ctx, tx, affected, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			if newSeq > seq {
				seq = newSeq
			}
			id := accountID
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

// DeleteAccount 以墓碑记录删除账户并返回提交元数据。
func (e *Engine) DeleteAccount(ctx context.Context, sc Scope, accountID string) (*CommitMeta, error) {
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          map[string]any{},
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			row, found, err := loadEntityForMutation(ctx, tx, accountProjectionSpec(), sc.UserID, accountID, "acc")
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			oldName, _ := trimString(row["name"])
			linked := 0
			if oldName != "" {
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM read_tx_projection
					WHERE ledger_id = ? AND (account_name = ? OR from_account_name = ? OR to_account_name = ?)`,
					ledger.ID, oldName, oldName, oldName).Scan(&linked); err != nil {
					return nil, &UnexpectedError{Err: fmt.Errorf("查账户引用：%w", err)}
				}
			}
			if linked > 0 {
				return nil, validationf("write validation failed: account has linked transactions; reassign or delete the %d transactions first", linked)
			}
			seq, err := emitUserEntityDelete(ctx, tx, sc.UserID, "account", accountID, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			// 与上游 snapshot_mutator 一致：删除后从当前账本 items 移除旧账户名。
			if oldName != "" {
				for _, col := range []string{"account_name", "from_account_name", "to_account_name"} {
					if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET `+col+` = NULL
						WHERE ledger_id = ? AND `+col+` = ?`, ledger.ID, oldName); err != nil {
						return nil, &UnexpectedError{Err: fmt.Errorf("移除账户名引用：%w", err)}
					}
				}
			}
			id := accountID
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

// ============================================================================
// 分类
// ============================================================================

func categoryRowName(row map[string]any) string {
	s, _ := trimString(row["name"])
	return s
}

func categoryRowKind(row map[string]any) string {
	s, _ := trimString(row["kind"])
	return s
}

func categoryIsChild(row, parent map[string]any) bool {
	if row == nil || parent == nil {
		return false
	}
	rowID := stringValue(row["syncId"])
	parentID := stringValue(parent["syncId"])
	if rowID == parentID {
		return false
	}
	if pid, _ := trimString(row["parentSyncId"]); pid != "" {
		return pid == parentID
	}
	parentName := categoryRowName(parent)
	if parentName == "" {
		return false
	}
	rowParentName, _ := trimString(row["parentName"])
	return categoryRowKind(row) == categoryRowKind(parent) && rowParentName == parentName
}

func categoryLevelIsOne(level any) bool {
	if level == nil {
		return true
	}
	n, ok := intValue(level)
	return !ok || n == 1
}

func setCategoryParent(rows []map[string]any, category, payload map[string]any, creating bool) error {
	explicit := creating
	if _, ok := payload["parent_sync_id"]; ok {
		explicit = true
	}
	if _, ok := payload["parent_name"]; ok {
		explicit = true
	}
	parentID, _ := trimString(category["parentSyncId"])
	parentName, _ := trimString(category["parentName"])
	if raw, has := payload["parent_sync_id"]; has {
		pid, _ := trimString(raw)
		if pid != "" {
			parentID = pid
			parentName = ""
		} else {
			parentID = ""
			if nm, ok := payload["parent_name"]; ok {
				parentName, _ = trimString(nm)
			} else {
				parentName = ""
			}
		}
	} else if raw, has := payload["parent_name"]; has {
		newName, _ := trimString(raw)
		if newName != parentName {
			parentID = ""
		}
		parentName = newName
	}

	kind := categoryRowKind(category)
	candidates := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if stringValue(row["syncId"]) == stringValue(category["syncId"]) {
			continue
		}
		if categoryRowKind(row) != kind {
			continue
		}
		if !categoryLevelIsOne(row["level"]) {
			continue
		}
		if pid, _ := trimString(row["parentSyncId"]); pid != "" {
			continue
		}
		if pn, _ := trimString(row["parentName"]); pn != "" {
			continue
		}
		candidates = append(candidates, row)
	}
	var matches []map[string]any
	if parentID != "" {
		for _, row := range candidates {
			if stringValue(row["syncId"]) == parentID {
				matches = append(matches, row)
			}
		}
	} else if parentName != "" {
		for _, row := range candidates {
			if categoryRowName(row) == parentName {
				matches = append(matches, row)
			}
		}
	}
	if parentID != "" || parentName != "" {
		if len(matches) != 1 {
			if explicit {
				return validationf("write validation failed: invalid category parent")
			}
			return nil
		}
		if n, ok := intValue(payload["level"]); ok && n == 1 {
			return validationf("write validation failed: top-level category cannot have a parent")
		}
		category["parentSyncId"] = stringValue(matches[0]["syncId"])
		category["parentName"] = categoryRowName(matches[0])
		category["level"] = int64(2)
	} else if explicit {
		if n, ok := intValue(category["level"]); ok && n == 2 {
			return validationf("write validation failed: child category requires a parent")
		}
		category["parentSyncId"] = nil
		category["parentName"] = nil
	}
	return nil
}

func validateCategoryNameKindUnique(rows []map[string]any, name, kind, excludeSyncID string) error {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, row := range rows {
		if stringValue(row["syncId"]) == excludeSyncID {
			continue
		}
		if strings.ToLower(categoryRowName(row)) == want && categoryRowKind(row) == kind {
			return validationf("write validation failed: duplicated category")
		}
	}
	return nil
}

func normalizeCategoryKind(v any) (string, error) {
	kind, _ := trimString(v)
	if kind == "" {
		kind = "expense"
	}
	switch kind {
	case "expense", "income", "transfer":
		return kind, nil
	default:
		return "", validationf("write validation failed: invalid category kind")
	}
}

func renameCascadeCategoryTx(ctx context.Context, tx *sql.Tx, userID, ledgerID, categoryID, oldName, oldKind, newName, newKind string) ([]txRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ledger_id, sync_id, user_id FROM read_tx_projection
		WHERE user_id = ? AND ledger_id = ? AND (category_sync_id = ? OR (category_name = ? AND category_kind = ?))
		ORDER BY ledger_id, sync_id`, userID, ledgerID, categoryID, oldName, oldKind)
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("查分类改名引用：%w", err)}
	}
	var refs []txRef
	for rows.Next() {
		var ref txRef
		if err := rows.Scan(&ref.ledgerID, &ref.syncID, &ref.userID); err != nil {
			_ = rows.Close()
			return nil, &UnexpectedError{Err: err}
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, &UnexpectedError{Err: err}
	}
	_ = rows.Close()
	if _, err := tx.ExecContext(ctx, `
		UPDATE read_tx_projection SET category_name = ?, category_kind = ?
		WHERE user_id = ? AND (category_sync_id = ? OR (category_name = ? AND category_kind = ?))`,
		newName, newKind, userID, categoryID, oldName, oldKind); err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("分类改名级联：%w", err)}
	}
	return refs, nil
}

// CreateCategory 创建分类并返回提交元数据。
func (e *Engine) CreateCategory(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			name, _ := trimString(payload["name"])
			if name == "" {
				return nil, validationf("write validation failed: name is required")
			}
			if len([]rune(name)) > 255 {
				return nil, validationf("write validation failed: name is too long")
			}
			kind := "expense"
			if v, ok := payload["kind"]; ok {
				var err error
				kind, err = normalizeCategoryKind(v)
				if err != nil {
					return nil, err
				}
			}
			dup, err := categoryNameKindDuplicate(ctx, tx, sc.UserID, name, kind, "")
			if err != nil {
				return nil, err
			}
			if dup {
				return nil, validationf("write validation failed: duplicated category")
			}
			categoryID := newSyncID("cat")
			item := map[string]any{
				"syncId":          categoryID,
				"name":            name,
				"kind":            kind,
				"level":           optionalSnapInt(payload["level"]),
				"sortOrder":       optionalSnapInt(payload["sort_order"]),
				"icon":            optionalSnapString(payload["icon"]),
				"iconType":        optionalSnapString(payload["icon_type"]),
				"customIconPath":  optionalSnapString(payload["custom_icon_path"]),
				"iconCloudFileId": optionalSnapString(payload["icon_cloud_file_id"]),
				"iconCloudSha256": optionalSnapString(payload["icon_cloud_sha256"]),
				"parentSyncId":    nil,
				"parentName":      nil,
			}
			if err := setCategoryParentSQL(ctx, tx, sc.UserID, item, payload, true); err != nil {
				return nil, err
			}
			// Material 分类缺省 icon 时按名称补默认图标；custom/community 不覆盖。
			item = EnsureMaterialCategoryIcon(item)
			markActor(item, sc.UserID, true)
			seq, err := emitUserEntityUpsert(ctx, tx, sc.UserID, "category", categoryID, item, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			id := categoryID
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

// UpdateCategory 更新分类并返回提交元数据。
func (e *Engine) UpdateCategory(ctx context.Context, sc Scope, categoryID string, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			item, found, err := loadEntityForMutation(ctx, tx, categoryProjectionSpec(), sc.UserID, categoryID, "cat")
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			oldName := categoryRowName(item)
			oldKind := categoryRowKind(item)
			children, err := categoryChildrenSQL(ctx, tx, sc.UserID, item)
			if err != nil {
				return nil, err
			}
			if len(children) > 0 {
				reject := false
				if raw, ok := payload["kind"]; ok && strings.TrimSpace(stringValue(raw)) != oldKind {
					reject = true
				}
				if n, ok := intValue(payload["level"]); ok && n == 2 {
					reject = true
				}
				if s, _ := trimString(payload["parent_sync_id"]); s != "" {
					reject = true
				}
				if s, _ := trimString(payload["parent_name"]); s != "" {
					reject = true
				}
				if reject {
					return nil, validationf("write validation failed: category with children cannot change kind or parent")
				}
			}

			if v, ok := payload["name"]; ok {
				name, _ := trimString(v)
				if name == "" {
					return nil, validationf("write validation failed: name is required")
				}
				if len([]rune(name)) > 255 {
					return nil, validationf("write validation failed: name is too long")
				}
				item["name"] = name
			}
			if v, ok := payload["kind"]; ok {
				kind := strings.TrimSpace(stringValue(v))
				if kind != "expense" && kind != "income" && kind != "transfer" {
					return nil, validationf("write validation failed: invalid category kind")
				}
				item["kind"] = kind
			}
			for _, m := range []struct{ reqKey, snapKey string }{
				{"level", "level"},
				{"sort_order", "sortOrder"},
				{"icon", "icon"},
				{"icon_type", "iconType"},
				{"custom_icon_path", "customIconPath"},
				{"icon_cloud_file_id", "iconCloudFileId"},
				{"icon_cloud_sha256", "iconCloudSha256"},
			} {
				if v, ok := payload[m.reqKey]; ok {
					switch m.snapKey {
					case "level", "sortOrder":
						item[m.snapKey] = optionalSnapInt(v)
					default:
						item[m.snapKey] = optionalSnapString(v)
					}
				}
			}
			if err := setCategoryParentSQL(ctx, tx, sc.UserID, item, payload, false); err != nil {
				return nil, err
			}
			// 改名/显式清空 icon/切回 material 时都要在发出事件前补齐，保证 wire
			// 事件与投影一致；已有非空 icon 不会被覆盖。
			item = EnsureMaterialCategoryIcon(item)
			newName := categoryRowName(item)
			newKind := categoryRowKind(item)
			dup, err := categoryNameKindDuplicate(ctx, tx, sc.UserID, newName, newKind, categoryID)
			if err != nil {
				return nil, err
			}
			if dup {
				return nil, validationf("write validation failed: duplicated category")
			}

			var affectedTx []txRef
			cascade := oldName != "" && oldKind != "" && (oldName != newName || oldKind != newKind)
			if cascade {
				affectedTx, err = renameCascadeCategoryTx(ctx, tx, sc.UserID, ledger.ID, categoryID, oldName, oldKind, newName, newKind)
				if err != nil {
					return nil, err
				}
				for _, child := range children {
					child["parentSyncId"] = categoryID
					child["parentName"] = newName
				}
			}
			markActor(item, sc.UserID, false)
			seq, err := emitUserEntityUpsertWire(ctx, tx, sc.UserID, "category", categoryID, item, nonNilWire(item), sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			maxSeq := seq
			if cascade {
				for _, child := range children {
					childID := stringValue(child["syncId"])
					childSeq, err := emitUserEntityUpsertWire(ctx, tx, sc.UserID, "category", childID, child, nonNilWire(child), sc.DeviceID, now)
					if err != nil {
						return nil, err
					}
					if childSeq > maxSeq {
						maxSeq = childSeq
					}
				}
			}
			txSeq, err := reemitTransactions(ctx, tx, affectedTx, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			if txSeq > maxSeq {
				maxSeq = txSeq
			}
			id := categoryID
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     maxSeq,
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

// DeleteCategory 以墓碑记录删除分类并返回提交元数据。
func (e *Engine) DeleteCategory(ctx context.Context, sc Scope, categoryID string) (*CommitMeta, error) {
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          map[string]any{},
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			item, found, err := loadEntityForMutation(ctx, tx, categoryProjectionSpec(), sc.UserID, categoryID, "cat")
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			children, err := categoryChildrenSQL(ctx, tx, sc.UserID, item)
			if err != nil {
				return nil, err
			}
			childCount := len(children)
			if childCount > 0 {
				return nil, validationf("write validation failed: category has %d child categories", childCount)
			}
			oldName := categoryRowName(item)
			oldKind := categoryRowKind(item)
			if oldName != "" && oldKind != "" {
				var txCount int
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM read_tx_projection
					WHERE ledger_id = ? AND category_name = ? AND category_kind = ?`,
					ledger.ID, oldName, oldKind).Scan(&txCount); err != nil {
					return nil, &UnexpectedError{Err: fmt.Errorf("查分类交易引用：%w", err)}
				}
				if txCount > 0 {
					return nil, validationf("write validation failed: category has %d transactions", txCount)
				}
			}
			seq, err := emitUserEntityDelete(ctx, tx, sc.UserID, "category", categoryID, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			id := categoryID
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

// ============================================================================
// 预算
// ============================================================================

func normalizeBudgetPeriod(v any) string {
	s := strings.ToLower(strings.TrimSpace(stringValue(v)))
	switch s {
	case "monthly", "weekly", "yearly":
		return s
	default:
		return "monthly"
	}
}

func normalizeBudgetType(v any) string {
	s := strings.ToLower(strings.TrimSpace(stringValue(v)))
	if s == "category" {
		return "category"
	}
	return "total"
}

// CreateBudget 创建预算并返回提交元数据。
func (e *Engine) CreateBudget(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			btype := normalizeBudgetType(payload["type"])
			categoryID := ""
			if s, _ := trimString(payload["category_id"]); s != "" {
				categoryID = s
			}
			period := normalizeBudgetPeriod(payload["period"])
			if btype == "total" {
				var one int
				err := tx.QueryRowContext(ctx, `
					SELECT 1 FROM read_budget_projection
					WHERE ledger_id = ? AND LOWER(TRIM(COALESCE(budget_type, ''))) <> 'category'
					LIMIT 1`, ledger.ID).Scan(&one)
				if err == nil {
					return nil, validationf("write validation failed: total budget already exists")
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, &UnexpectedError{Err: fmt.Errorf("查总预算：%w", err)}
				}
			} else {
				if categoryID == "" {
					return nil, validationf("write validation failed: category budget requires category_id")
				}
				var one int
				err := tx.QueryRowContext(ctx, `
					SELECT 1 FROM read_budget_projection
					WHERE ledger_id = ? AND LOWER(TRIM(COALESCE(budget_type, ''))) = 'category'
					  AND COALESCE(category_sync_id, '') = ?
					LIMIT 1`, ledger.ID, categoryID).Scan(&one)
				if err == nil {
					return nil, validationf("write validation failed: category budget already exists")
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, &UnexpectedError{Err: fmt.Errorf("查分类预算：%w", err)}
				}
			}
			amountRaw := optionalSnapFloat(payload["amount"])
			amount, ok := amountRaw.(float64)
			if !ok || math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
				return nil, validationf("write validation failed: budget amount must be > 0")
			}
			var startDay int64 = 1
			if raw, ok := payload["start_day"]; ok && raw != nil {
				if n, valid := intValue(raw); valid {
					startDay = n
				} else if s := strings.TrimSpace(stringValue(raw)); s != "" {
					return nil, validationf("write validation failed: start_day out of range")
				}
			}
			if startDay < 1 || startDay > 28 {
				return nil, validationf("write validation failed: start_day out of range")
			}
			enabled := true
			if raw, ok := payload["enabled"]; ok && raw != nil {
				enabled = looseBool(raw, true)
			}
			budgetID := newSyncID("bgt")
			var catVal any
			if btype == "category" {
				catVal = categoryID
			}
			item := map[string]any{
				"syncId":       budgetID,
				"type":         btype,
				"categoryId":   catVal,
				"amount":       amount,
				"period":       period,
				"startDay":     startDay,
				"enabled":      enabled,
				"ledgerSyncId": ledger.ExternalID,
			}
			markActor(item, sc.UserID, true)
			seq, err := emitLedgerEntityUpsert(ctx, tx, ledger, "budget", budgetID, item, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			id := budgetID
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

// UpdateBudget 更新预算并返回提交元数据。
func (e *Engine) UpdateBudget(ctx context.Context, sc Scope, budgetID string, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			item, _, found, err := readProjectionPayload(ctx, tx, budgetProjectionSpec(), ledger.ID, budgetID)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			if !found {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			item["ledgerSyncId"] = ledger.ExternalID
			if raw, ok := payload["amount"]; ok {
				amountRaw := optionalSnapFloat(raw)
				amount, valid := amountRaw.(float64)
				if !valid || math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
					return nil, validationf("write validation failed: budget amount must be > 0")
				}
				item["amount"] = amount
			}
			if raw, ok := payload["period"]; ok {
				item["period"] = normalizeBudgetPeriod(raw)
			}
			if raw, ok := payload["start_day"]; ok {
				var startDay int64 = 1
				if raw != nil {
					if n, valid := intValue(raw); valid {
						startDay = n
					} else {
						return nil, validationf("write validation failed: start_day out of range")
					}
				}
				if startDay < 1 || startDay > 28 {
					return nil, validationf("write validation failed: start_day out of range")
				}
				item["startDay"] = startDay
			}
			if raw, ok := payload["enabled"]; ok {
				if raw == nil {
					item["enabled"] = false
				} else {
					item["enabled"] = looseBool(raw, false)
				}
			}
			markActor(item, sc.UserID, false)
			seq, err := emitLedgerEntityUpsertWire(ctx, tx, ledger, "budget", budgetID, item, nonNilWire(item), sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			id := budgetID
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

// DeleteBudget 以墓碑记录删除预算并返回提交元数据。
func (e *Engine) DeleteBudget(ctx context.Context, sc Scope, budgetID string) (*CommitMeta, error) {
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          map[string]any{},
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			row, _, found, err := readProjectionPayload(ctx, tx, budgetProjectionSpec(), ledger.ID, budgetID)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			if !found || row == nil {
				return nil, &NotFoundError{Message: "Entity not found"}
			}
			seq, err := emitLedgerEntityDelete(ctx, tx, ledger, "budget", budgetID, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			id := budgetID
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
