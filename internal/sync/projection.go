package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

func newJSONDecoder(s string) *json.Decoder {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	return dec
}

// projectionColumns 是按 merge spec 写列时的固定顺序；列名全部来自生成物。
type projectionRow struct {
	columns []string
	values  []any
}

func (p *projectionRow) add(column string, value any) {
	p.columns = append(p.columns, column)
	p.values = append(p.values, value)
}

func derefString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func stringOrEmpty(p *string) string {
	if p == nil {
		return ""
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
	switch x := v.(type) {
	case string:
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
	default:
		b, err := pyjson.Dumps(x)
		if err != nil {
			return nil
		}
		return string(b)
	}
}

func tagsCSVValue(v any) any {
	return write.TagsCSVValue(v)
}

// tagSyncIDsJSON 对齐上游：空数组落 NULL，非空数组存 JSON 文本。
func tagSyncIDsJSON(v any) any {
	return write.TagSyncIDsJSON(v)
}

// attachmentsJSON 必须保留三态：缺键/None → NULL（快照省略），[] → "[]"，有值 → JSON。
func attachmentsJSON(v any) any {
	return write.AttachmentsJSON(v)
}

func timeColumnValue(v any, now time.Time) any {
	if t, ok := parsePayloadTime(v, nil); ok {
		return store.FormatTime(t)
	}
	return store.FormatTime(now)
}

func projectionColumnValue(spec contract.MergeSpec, field contract.MergeField, merged map[string]any, syncID string, now time.Time) any {
	return write.ProjectionColumnValue(spec, field, merged, syncID, now)
}

// upsertProjectionRow 按 spec 的列与作用域写一行，ON CONFLICT 更新所有非主键列。
func upsertProjectionRow(ctx context.Context, tx *sql.Tx, spec contract.MergeSpec, scopeKey, ownerUserID string, sourceSeq int64, syncID string, merged map[string]any, now time.Time) error {
	return write.UpsertProjectionRow(ctx, tx, spec, scopeKey, ownerUserID, sourceSeq, syncID, merged, now)
}

func upsertLedgerEntity(entity string) upsertHandler {
	return func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID string, sourceSeq int64, syncID string, payload map[string]any, now time.Time) error {
		if ref == nil {
			return fmt.Errorf("%w: ledger-scoped entity %s 缺少账本", ErrInvalidRequest, entity)
		}
		spec, ok := contract.MergeSpecFor(ScopeLedger, entity)
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownEntity, entity)
		}
		if entity == "transaction" {
			payload = normalizeTransactionAccounts(payload)
		}
		return upsertProjectionRow(ctx, tx, spec, ref.ID, ref.UserID, sourceSeq, syncID, payload, now)
	}
}

func upsertUserEntity(entity string) upsertHandler {
	return func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID string, sourceSeq int64, syncID string, payload map[string]any, now time.Time) error {
		spec, ok := contract.MergeSpecFor(ScopeUser, entity)
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownEntity, entity)
		}
		existing, found, err := readProjectionPayload(ctx, tx, spec, userID, syncID)
		if err != nil {
			return err
		}
		// issue #126 的 apply 侧兼容处理：绕过 push 校验的旁路写入若分类不合法，直接跳过
		// 投影而不让异常数据污染 user_category_projection；Material 空 icon 同时补齐。
		if entity == "category" {
			validated, reason, err := validateCategoryUpsertPayload(ctx, tx, userID, syncID, payload)
			if err != nil {
				return err
			}
			if reason != "" {
				return nil
			}
			payload = write.EnsureMaterialCategoryIcon(validated)
		}
		if err := runRenameCascade(ctx, tx, entity, userID, syncID, payload, existing, found); err != nil {
			return err
		}
		if entity == "category" {
			payload, err = prepareCategoryParent(ctx, tx, userID, syncID, payload)
			if err != nil {
				return err
			}
		}
		if entity == "exchange_rate_override" {
			syncVal := looseString(payload["syncId"])
			base := looseString(payload["baseCurrency"])
			quote := looseString(payload["quoteCurrency"])
			rate := looseString(payload["rate"])
			if syncVal == nil || *syncVal == "" || base == nil || *base == "" ||
				quote == nil || *quote == "" || rate == nil || *rate == "" {
				return nil
			}
		}
		return upsertProjectionRow(ctx, tx, spec, userID, userID, sourceSeq, syncID, payload, now)
	}
}

func prepareCategoryParent(ctx context.Context, tx *sql.Tx, userID, syncID string, payload map[string]any) (map[string]any, error) {
	out := cloneMap(payload)
	parentName := looseString(out["parentName"])
	parentRaw, hasParentKey := out["parentSyncId"]
	parentID := looseString(parentRaw)
	kind := looseString(out["kind"])
	explicitEmpty := hasParentKey && parentRaw != nil && parentID != nil && *parentID == ""
	if explicitEmpty {
		out["parentSyncId"] = ""
		return out, nil
	}
	if parentID == nil || *parentID == "" {
		if parentName != nil && *parentName != "" {
			ids, err := findParentCategoryIDs(ctx, tx, userID, *parentName, kind, syncID)
			if err != nil {
				return nil, err
			}
			if len(ids) == 1 {
				out["parentSyncId"] = ids[0]
				parentID = &ids[0]
			} else {
				out["parentSyncId"] = nil
				parentID = nil
			}
		} else if !hasParentKey || parentRaw == nil {
			out["parentSyncId"] = nil
		}
	}
	if parentID != nil && *parentID != "" {
		var parentKind sql.NullString
		var parentLevel sql.NullInt64
		var actualName sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT sync_id, name, kind, level FROM user_category_projection
			WHERE user_id = ? AND sync_id = ? AND COALESCE(level, 1) = 1`, userID, *parentID).Scan(
			new(string), &actualName, &parentKind, &parentLevel)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("读父分类：%w", err)
		}
		if err == nil {
			kindStr := ""
			if kind != nil {
				kindStr = *kind
			}
			parentKindStr := ""
			if parentKind.Valid {
				parentKindStr = parentKind.String
			}
			if parentKind.Valid && parentKindStr == kindStr {
				if actualName.Valid {
					out["parentName"] = actualName.String
				} else {
					out["parentName"] = nil
				}
			}
		}
	}
	return out, nil
}

func findParentCategoryIDs(ctx context.Context, tx *sql.Tx, userID, parentName string, kind *string, excludeSyncID string) ([]string, error) {
	query := `SELECT sync_id FROM user_category_projection
		WHERE user_id = ? AND name = ? AND COALESCE(level, 1) = 1 AND sync_id != ?`
	args := []any{userID, parentName, excludeSyncID}
	if kind != nil {
		query += ` AND kind = ?`
		args = append(args, *kind)
	} else {
		query += ` AND kind IS NULL`
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("按名查父分类：%w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// runRenameCascade 在写当前实体之前刷新该用户全部账本的去规范化列。
func runRenameCascade(ctx context.Context, tx *sql.Tx, entityType, userID, syncID string, payload, existing map[string]any, found bool) error {
	newNameVal := looseString(payload["name"])
	if newNameVal == nil || *newNameVal == "" {
		return nil
	}
	newName := *newNameVal
	oldName := ""
	if found {
		if s := looseString(existing["name"]); s != nil {
			oldName = strings.TrimSpace(*s)
		}
	}
	if oldName == "" || oldName == newName {
		return nil
	}
	switch entityType {
	case "account":
		if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET account_name = ? WHERE user_id = ? AND account_sync_id = ?`, newName, userID, syncID); err != nil {
			return fmt.Errorf("账号改名级联：%w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET from_account_name = ? WHERE user_id = ? AND from_account_sync_id = ?`, newName, userID, syncID); err != nil {
			return fmt.Errorf("转出账号改名级联：%w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET to_account_name = ? WHERE user_id = ? AND to_account_sync_id = ?`, newName, userID, syncID); err != nil {
			return fmt.Errorf("转入账号改名级联：%w", err)
		}
	case "category":
		newKind := ""
		if s := looseString(payload["kind"]); s != nil {
			newKind = strings.TrimSpace(*s)
		}
		if newKind != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET category_name = ?, category_kind = ? WHERE user_id = ? AND category_sync_id = ?`,
				newName, newKind, userID, syncID); err != nil {
				return fmt.Errorf("分类改名级联：%w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET category_name = ? WHERE user_id = ? AND category_sync_id = ?`,
				newName, userID, syncID); err != nil {
				return fmt.Errorf("分类改名级联：%w", err)
			}
		}
		legacyKind := ""
		if found {
			if s := looseString(existing["kind"]); s != nil {
				legacyKind = strings.TrimSpace(*s)
			}
		}
		if legacyKind == "" {
			legacyKind = newKind
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE user_category_projection
			SET parent_name = ?, parent_sync_id = ?
			WHERE user_id = ? AND sync_id != ?
			  AND (parent_sync_id = ? OR (parent_sync_id IS NULL AND parent_name = ? AND COALESCE(kind, '') = ?))`,
			newName, syncID, userID, syncID, syncID, oldName, legacyKind); err != nil {
			return fmt.Errorf("子分类改名级联：%w", err)
		}
	case "tag":
		if err := renameCascadeTag(ctx, tx, userID, syncID, oldName, newName); err != nil {
			return err
		}
	}
	return nil
}

func renameCascadeTag(ctx context.Context, tx *sql.Tx, userID, tagSyncID, oldName, newName string) error {
	rows, err := tx.QueryContext(ctx, `SELECT ledger_id, sync_id, tags_csv, tag_sync_ids_json FROM read_tx_projection
		WHERE user_id = ? AND (tag_sync_ids_json LIKE ? OR tags_csv LIKE ?)`,
		userID, `%"`+tagSyncID+`"%`, "%"+oldName+"%")
	if err != nil {
		return fmt.Errorf("标签改名级联查询：%w", err)
	}
	type txRow struct {
		ledgerID, syncID string
		tagsCSV          sql.NullString
		tagIDs           sql.NullString
	}
	var candidates []txRow
	seen := map[string]bool{}
	for rows.Next() {
		var r txRow
		if err := rows.Scan(&r.ledgerID, &r.syncID, &r.tagsCSV, &r.tagIDs); err != nil {
			rows.Close()
			return err
		}
		key := r.ledgerID + "\x00" + r.syncID
		if !seen[key] {
			seen[key] = true
			candidates = append(candidates, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, r := range candidates {
		if !r.tagsCSV.Valid || r.tagsCSV.String == "" {
			continue
		}
		parts := strings.Split(r.tagsCSV.String, ",")
		changed := false
		trimmed := make([]string, 0, len(parts))
		seenName := map[string]bool{}
		for _, p := range parts {
			name := strings.TrimSpace(p)
			if name == "" {
				continue
			}
			if name == oldName {
				name = newName
				changed = true
			}
			if seenName[name] {
				continue
			}
			seenName[name] = true
			trimmed = append(trimmed, name)
		}
		if !changed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET tags_csv = ? WHERE ledger_id = ? AND sync_id = ?`,
			strings.Join(trimmed, ","), r.ledgerID, r.syncID); err != nil {
			return fmt.Errorf("标签改名级联写入：%w", err)
		}
	}
	return nil
}

func deleteLedgerEntity(entity string) deleteHandler {
	return func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID, syncID string) error {
		if ref == nil {
			return fmt.Errorf("%w: delete %s 缺少账本", ErrInvalidRequest, entity)
		}
		var table string
		switch entity {
		case "transaction":
			table = "read_tx_projection"
		case "budget":
			table = "read_budget_projection"
		default:
			return fmt.Errorf("%w: delete %s", ErrUnknownEntity, entity)
		}
		var gcIDs []string
		if entity == "transaction" {
			var err error
			gcIDs, err = attach.CollectTxAttachmentFileIDs(ctx, tx, ref.ID, syncID)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE ledger_id = ? AND sync_id = ?`, ref.ID, syncID); err != nil {
			return fmt.Errorf("删除投影 %s/%s：%w", table, syncID, err)
		}
		if entity == "transaction" && len(gcIDs) > 0 {
			attach.ScheduleLedgerGC(ctx, ref.ID, gcIDs)
		}
		return nil
	}
}

func deleteUserEntity(entity string) deleteHandler {
	return func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID, syncID string) error {
		var table string
		switch entity {
		case "account":
			table = "user_account_projection"
		case "category":
			table = "user_category_projection"
		case "tag":
			table = "user_tag_projection"
		case "exchange_rate_override":
			table = "user_exchange_rate_projection"
		default:
			return fmt.Errorf("%w: delete %s", ErrUnknownEntity, entity)
		}
		if entity == "tag" {
			if err := detachTagReferences(ctx, tx, userID, syncID); err != nil {
				return err
			}
		}
		var gcIcons []string
		if entity == "category" {
			var err error
			gcIcons, err = attach.CollectCategoryIconFileIDs(ctx, tx, userID, syncID)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE user_id = ? AND sync_id = ?`, userID, syncID); err != nil {
			return fmt.Errorf("删除投影 %s/%s：%w", table, syncID, err)
		}
		if entity == "category" && len(gcIcons) > 0 {
			attach.ScheduleUserGC(ctx, userID, gcIcons)
		}
		return nil
	}
}

func detachTagReferences(ctx context.Context, tx *sql.Tx, userID, syncID string) error {
	var oldName sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT name FROM user_tag_projection WHERE user_id = ? AND sync_id = ?`, userID, syncID).Scan(&oldName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("读标签旧名：%w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT ledger_id, sync_id, tags_csv, tag_sync_ids_json FROM read_tx_projection
		WHERE user_id = ? AND (tag_sync_ids_json LIKE ? OR tags_csv LIKE ?)`,
		userID, `%"`+syncID+`"%`, "%"+oldName.String+"%")
	if err != nil {
		return fmt.Errorf("查标签引用：%w", err)
	}
	type row struct {
		ledgerID, syncID string
		tagsCSV          sql.NullString
		tagIDs           sql.NullString
	}
	var candidates []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ledgerID, &r.syncID, &r.tagsCSV, &r.tagIDs); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range candidates {
		changed := false
		newIDs := r.tagIDs.String
		if r.tagIDs.Valid && r.tagIDs.String != "" {
			var ids []any
			if err := json.Unmarshal([]byte(r.tagIDs.String), &ids); err == nil {
				remaining := make([]any, 0, len(ids))
				removed := false
				for _, item := range ids {
					if s, ok := item.(string); ok && s == syncID {
						removed = true
						continue
					}
					remaining = append(remaining, item)
				}
				if removed {
					changed = true
					if len(remaining) == 0 {
						newIDs = ""
					} else {
						b, err := pyjson.Dumps(remaining)
						if err != nil {
							return err
						}
						newIDs = string(b)
					}
				}
			}
		}
		newCSV := r.tagsCSV.String
		if oldName.Valid && oldName.String != "" && r.tagsCSV.Valid && r.tagsCSV.String != "" {
			parts := strings.Split(r.tagsCSV.String, ",")
			kept := make([]string, 0, len(parts))
			seenName := map[string]bool{}
			for _, p := range parts {
				name := strings.TrimSpace(p)
				if name == "" || name == oldName.String {
					continue
				}
				if seenName[name] {
					continue
				}
				seenName[name] = true
				kept = append(kept, name)
			}
			candidateCSV := strings.Join(kept, ",")
			if candidateCSV != r.tagsCSV.String {
				newCSV = candidateCSV
				changed = true
			}
		}
		if !changed {
			continue
		}
		var tagIDsArg any
		if newIDs != "" {
			tagIDsArg = newIDs
		}
		var csvArg any
		if newCSV != "" {
			csvArg = newCSV
		}
		if _, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET tags_csv = ?, tag_sync_ids_json = ? WHERE ledger_id = ? AND sync_id = ?`,
			csvArg, tagIDsArg, r.ledgerID, r.syncID); err != nil {
			return fmt.Errorf("摘除标签引用：%w", err)
		}
	}
	return nil
}

func applyLedgerMeta(ctx context.Context, tx *sql.Tx, ledgerID string, payload map[string]any) error {
	if payload == nil {
		return nil
	}
	if v, ok := payload["ledgerName"].(string); ok {
		if s := strings.TrimSpace(v); s != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE ledgers SET name = ? WHERE id = ?`, s, ledgerID); err != nil {
				return fmt.Errorf("更新账本名：%w", err)
			}
		}
	}
	if v, ok := payload["currency"].(string); ok {
		if s := strings.TrimSpace(v); s != "" {
			r := []rune(s)
			if len(r) > 16 {
				s = string(r[:16])
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ledgers SET currency = ? WHERE id = ?`, s, ledgerID); err != nil {
				return fmt.Errorf("更新账本币种：%w", err)
			}
		}
	}
	if v, ok := payload["monthStartDay"]; ok {
		if n, valid := monthStartDayValue(v); valid {
			if n < 1 {
				n = 1
			}
			if n > 28 {
				n = 28
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ledgers SET month_start_day = ? WHERE id = ?`, n, ledgerID); err != nil {
				return fmt.Errorf("更新账本起始日：%w", err)
			}
		}
	}
	return nil
}

func monthStartDayValue(v any) (int, bool) {
	switch x := v.(type) {
	case bool:
		return 0, false
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.Trunc(x) != x || math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case json.Number:
		i, err := x.Int64()
		if err != nil {
			f, ferr := x.Float64()
			if ferr != nil || math.Trunc(f) != f {
				return 0, false
			}
			return int(f), true
		}
		return int(i), true
	default:
		return 0, false
	}
}
