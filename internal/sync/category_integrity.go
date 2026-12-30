package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

// validateCategoryUpsertPayload 复刻上游 sync_applier.validate_category_upsert_payload
// （issue #126）：校验 merge 后的分类 upsert payload，返回规范化副本。
// reason 非空表示完整性拒绝（文本即回执里的 reason）；err 只用于数据库读取失败。
func validateCategoryUpsertPayload(
	ctx context.Context,
	tx *sql.Tx,
	userID, syncID string,
	merged map[string]any,
) (map[string]any, string, error) {
	name, ok := merged["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return nil, ReasonInvalidCategoryName, nil
	}
	out := cloneMap(merged)
	out["name"] = strings.TrimSpace(name)

	kind := ""
	if raw, ok := out["kind"].(string); ok {
		kind = strings.TrimSpace(raw)
	}
	if kind != "expense" && kind != "income" && kind != "transfer" {
		return nil, ReasonInvalidCategoryKind, nil
	}
	out["kind"] = kind

	level, ok := categoryLevelValue(out["level"])
	if !ok || (level != 1 && level != 2) {
		return nil, ReasonInvalidCategoryLevel, nil
	}

	parentSyncID := ""
	if s, ok := out["parentSyncId"].(string); ok {
		parentSyncID = strings.TrimSpace(s)
	}
	parentName := ""
	if s, ok := out["parentName"].(string); ok {
		parentName = strings.TrimSpace(s)
	}

	existingName, existingKind, hasExisting, err := categoryExistingIdentity(ctx, tx, userID, syncID)
	if err != nil {
		return nil, "", err
	}
	if hasExisting {
		hasChildren, err := categoryHasChildren(ctx, tx, userID, syncID, existingName, existingKind)
		if err != nil {
			return nil, "", err
		}
		if hasChildren && (level == 2 || parentSyncID != "" || parentName != "" ||
			(existingKind.Valid && kind != existingKind.String)) {
			return nil, ReasonInvalidCategoryParent, nil
		}
	}

	if level == 1 {
		if parentSyncID != "" || parentName != "" {
			return nil, ReasonInvalidCategoryParent, nil
		}
		return out, "", nil
	}

	parentID, parentNameActual, found, ambiguous, err := findValidCategoryParent(
		ctx, tx, userID, syncID, kind, parentSyncID, parentName)
	if err != nil {
		return nil, "", err
	}
	if ambiguous {
		// 同名一级分类歧义：上游现有规则是不猜、也不拒绝，保留 parentName 且不解析 ID。
		return out, "", nil
	}
	if !found {
		return nil, ReasonInvalidCategoryParent, nil
	}
	out["parentSyncId"] = parentID
	if parentNameActual.Valid {
		out["parentName"] = parentNameActual.String
	} else {
		out["parentName"] = nil
	}
	return out, "", nil
}

// categoryLevelValue 对齐 Python：缺省/null/空串 → 1；bool 拒绝；数值截断；
// 字符串按 int() 解析（允许两端空白与正负号，不接受小数）。
func categoryLevelValue(v any) (int, bool) {
	switch x := v.(type) {
	case nil:
		return 1, true
	case bool:
		return 0, false
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int(f), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), true
		}
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int(f), true
	case string:
		if x == "" {
			return 1, true
		}
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func categoryExistingIdentity(ctx context.Context, tx *sql.Tx, userID, syncID string) (name, kind sql.NullString, found bool, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT name, kind FROM user_category_projection
		WHERE user_id = ? AND sync_id = ?`, userID, syncID).Scan(&name, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return name, kind, false, nil
	}
	if err != nil {
		return name, kind, false, err
	}
	return name, kind, true, nil
}

func categoryHasChildren(ctx context.Context, tx *sql.Tx, userID, syncID string, existingName, existingKind sql.NullString) (bool, error) {
	query := `SELECT 1 FROM user_category_projection
		WHERE user_id = ? AND sync_id != ? AND (parent_sync_id = ?`
	args := []any{userID, syncID, syncID}
	if existingName.Valid && existingName.String != "" {
		if existingKind.Valid {
			query += ` OR (nullif(trim(parent_sync_id), '') IS NULL AND parent_name = ? AND kind = ?)`
			args = append(args, existingName.String, existingKind.String)
		} else {
			query += ` OR (nullif(trim(parent_sync_id), '') IS NULL AND parent_name = ? AND kind IS NULL)`
			args = append(args, existingName.String)
		}
	}
	query += `) LIMIT 1`
	var one int
	err := tx.QueryRowContext(ctx, query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func findValidCategoryParent(
	ctx context.Context,
	tx *sql.Tx,
	userID, syncID, kind, parentSyncID, parentName string,
) (parentID string, parentNameActual sql.NullString, found, ambiguous bool, err error) {
	base := `SELECT sync_id, name FROM user_category_projection
		WHERE user_id = ? AND sync_id != ? AND kind = ? AND COALESCE(level, 1) = 1
		  AND nullif(trim(parent_sync_id), '') IS NULL
		  AND nullif(trim(parent_name), '') IS NULL`
	args := []any{userID, syncID, kind}
	if parentSyncID != "" {
		err = tx.QueryRowContext(ctx, base+` AND sync_id = ? LIMIT 1`,
			append(args, parentSyncID)...).Scan(&parentID, &parentNameActual)
		if errors.Is(err, sql.ErrNoRows) {
			return "", sql.NullString{}, false, false, nil
		}
		if err != nil {
			return "", sql.NullString{}, false, false, err
		}
		return parentID, parentNameActual, true, false, nil
	}
	if parentName == "" {
		return "", sql.NullString{}, false, false, nil
	}
	rows, err := tx.QueryContext(ctx, base+` AND name = ?`, append(args, parentName)...)
	if err != nil {
		return "", sql.NullString{}, false, false, err
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		id   string
		name sql.NullString
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.name); err != nil {
			return "", sql.NullString{}, false, false, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return "", sql.NullString{}, false, false, err
	}
	switch len(candidates) {
	case 1:
		return candidates[0].id, candidates[0].name, true, false, nil
	case 0:
		return "", sql.NullString{}, false, false, nil
	default:
		return "", sql.NullString{}, false, true, nil
	}
}
