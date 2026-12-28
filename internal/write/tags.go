package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func tagProjectionSpec() contract.MergeSpec {
	spec, _ := contract.MergeSpecFor(store.ScopeUser, "tag")
	return spec
}

// resolveAITagNameTx 复刻上游 _resolve_or_make_ai_tag_name：先找该用户已有
// 含 "AI" 的标签名，没有则按 locale 返回默认名。
func resolveAITagNameTx(ctx context.Context, tx *sql.Tx, userID, locale string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM user_tag_projection
		WHERE user_id = ? ORDER BY sync_id ASC`, userID)
	if err != nil {
		return "", &UnexpectedError{Err: fmt.Errorf("查 AI 标签：%w", err)}
	}
	defer rows.Close()
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			return "", &UnexpectedError{Err: err}
		}
		if name.Valid && strings.Contains(strings.ToUpper(name.String), "AI") {
			return name.String, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", &UnexpectedError{Err: err}
	}
	norm := strings.ToLower(locale)
	norm = strings.ReplaceAll(norm, "_", "-")
	switch {
	case strings.HasPrefix(norm, "zh-tw") || norm == "zh-hant" || norm == "zh-hk" || norm == "zh-mo":
		return "AI記帳", nil
	case strings.HasPrefix(norm, "zh"):
		return "AI记账", nil
	default:
		return "AI", nil
	}
}

// tagWirePayload 构造 tag 事件/投影 payload。color 作为可空字段参与三态。
func tagWirePayload(syncID, name string, color any) map[string]any {
	if color != nil {
		color = stringValue(color)
	}
	return map[string]any{"syncId": syncID, "name": name, "color": color}
}

func ensureTagNameUnique(ctx context.Context, tx *sql.Tx, userID, name, excludeSyncID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT sync_id, name FROM user_tag_projection WHERE user_id = ?`, userID)
	if err != nil {
		return &UnexpectedError{Err: fmt.Errorf("查标签重名：%w", err)}
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var existing sql.NullString
		if err := rows.Scan(&id, &existing); err != nil {
			return &UnexpectedError{Err: err}
		}
		if id == excludeSyncID {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(existing.String), name) {
			return validationf("write validation failed: duplicated tag")
		}
	}
	return rows.Err()
}

// validateTagNameUnique 在给定投影行集合上做标签重名校验（上游 create_tag 对
// snapshot["tags"] 的 strip().lower() 比较）。共享账本导入传入 owner 快照行。
func validateTagNameUnique(rows []map[string]any, name, excludeSyncID string) error {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, row := range rows {
		id, _ := row["syncId"].(string)
		if id == excludeSyncID {
			continue
		}
		existing, _ := row["name"].(string)
		if strings.ToLower(strings.TrimSpace(existing)) == want {
			return validationf("write validation failed: duplicated tag")
		}
	}
	return nil
}

// createTagRecordInTx 在事务内创建 user-global 标签并发一条 tag upsert 事件；
// validate 决定重名校验针对哪一份投影行。
func createTagRecordInTx(ctx context.Context, tx *sql.Tx, userID, deviceID string, payload map[string]any, now time.Time, validate func(name string) error) (string, int64, error) {
	name, ok := trimString(payload["name"])
	if !ok || name == "" {
		return "", 0, validationf("write validation failed: name is required")
	}
	if utf8.RuneCountInString(name) > 255 {
		return "", 0, validationf("write validation failed: name is too long")
	}
	if err := validate(name); err != nil {
		return "", 0, err
	}
	tagID := newSyncID("tag")
	color := payload["color"]
	wire := tagWirePayload(tagID, name, color)
	raw, err := encodeWirePayload(wire)
	if err != nil {
		return "", 0, &UnexpectedError{Err: err}
	}
	row := store.Change{
		Scope:             store.ScopeUser,
		ScopeKey:          userID,
		LedgerID:          nil,
		UserID:            userID,
		EntityType:        "tag",
		EntitySyncID:      tagID,
		Action:            store.ActionUpsert,
		Payload:           raw,
		UpdatedAt:         now,
		UpdatedByDeviceID: new(deviceID),
		UpdatedByUserID:   new(userID),
	}
	seq, err := appendChange(ctx, tx, &row)
	if err != nil {
		return "", 0, err
	}
	if err := upsertProjectionRow(ctx, tx, tagProjectionSpec(), userID, userID, seq, tagID, wire, now); err != nil {
		return "", 0, &UnexpectedError{Err: err}
	}
	if err := putEntity(ctx, tx, userID, "tag", tagID, wire, false, seq, now, deviceID); err != nil {
		return "", 0, err
	}
	return tagID, seq, nil
}

// createTagInTx 在事务内创建 user-global 标签并发一条 tag upsert 事件。
func createTagInTx(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, userID, deviceID string, payload map[string]any, now time.Time) (string, int64, error) {
	return createTagRecordInTx(ctx, tx, userID, deviceID, payload, now, func(name string) error {
		return ensureTagNameUnique(ctx, tx, userID, name, "")
	})
}

// createTagInTxValidated 按传入的校验行集合（导入时是 owner 快照行）校验标签重名，
// 事件与投影仍写入 userID（导入者）。公开 CreateTag 继续校验调用者自身投影。
func createTagInTxValidated(ctx context.Context, tx *sql.Tx, userID, deviceID string, payload map[string]any, now time.Time, validateRows []map[string]any) (string, int64, error) {
	return createTagRecordInTx(ctx, tx, userID, deviceID, payload, now, func(name string) error {
		return validateTagNameUnique(validateRows, name, "")
	})
}

// CreateTag 处理 POST /write/ledgers/{id}/tags。标签是 user-global 实体：
// 事件 scope=user、ledger_id=NULL，但调用方仍需通过路径账本的访问/角色校验。
func (e *Engine) CreateTag(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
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
			tagID, seq, err := createTagInTx(ctx, tx, ledger, sc.UserID, sc.DeviceID, payload, now)
			if err != nil {
				return nil, err
			}
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    sc.BaseChangeID,
				NewChangeID:     seq,
				ServerTimestamp: formatISO(now),
				EntityID:        &tagID,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*CommitMeta), nil
}

type txRef struct {
	ledgerID         string
	syncID           string
	userID           string
	ledgerExternalID string
}

// renameCascadeTag 用 SQL 批量把该用户全部账本里 tags_csv 的旧名段落替换成新名。
// 先按 LIKE 粗筛，再在 Go 侧按逗号分段精确匹配（避免"吃饭"误伤"吃饭AA"）。
// 返回受影响交易（按 ledger_id, sync_id 排序），由调用方在 tag 事件之后补发交易事件。
func renameCascadeTag(ctx context.Context, tx *sql.Tx, userID, ledgerID, tagSyncID, oldName, newName string) ([]txRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ledger_id, sync_id, tags_csv, tag_sync_ids_json, user_id
		FROM read_tx_projection
		WHERE user_id = ? AND (
			tag_sync_ids_json LIKE ? OR
			(tag_sync_ids_json IS NULL AND tags_csv LIKE ?)
		)`, userID, `%"`+tagSyncID+`"%`, "%"+oldName+"%")
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("标签改名级联查询：%w", err)}
	}
	type candidate struct {
		ref     txRef
		tagsCSV sql.NullString
	}
	var candidates []candidate
	for rows.Next() {
		var (
			ledgerID, syncID, owner string
			tagsCSV, tagIDs         sql.NullString
		)
		if err := rows.Scan(&ledgerID, &syncID, &tagsCSV, &tagIDs, &owner); err != nil {
			rows.Close()
			return nil, &UnexpectedError{Err: err}
		}
		candidates = append(candidates, candidate{
			ref:     txRef{ledgerID: ledgerID, syncID: syncID, userID: owner},
			tagsCSV: tagsCSV,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, &UnexpectedError{Err: err}
	}
	rows.Close()

	stmt, err := tx.PrepareContext(ctx, `UPDATE read_tx_projection SET tags_csv = ? WHERE ledger_id = ? AND sync_id = ?`)
	if err != nil {
		return nil, &UnexpectedError{Err: err}
	}
	defer stmt.Close()
	var affected []txRef
	for _, c := range candidates {
		if !c.tagsCSV.Valid || strings.TrimSpace(c.tagsCSV.String) == "" {
			continue
		}
		parts := strings.Split(c.tagsCSV.String, ",")
		check := make([]string, 0, len(parts))
		changed := false
		for _, p := range parts {
			name := strings.TrimSpace(p)
			if name == "" {
				continue
			}
			if name == oldName {
				name = newName
				changed = true
			}
			if !containsString(check, name) {
				check = append(check, name)
			}
		}
		if !changed {
			continue
		}
		if _, err := stmt.ExecContext(ctx, strings.Join(check, ","), c.ref.ledgerID, c.ref.syncID); err != nil {
			return nil, &UnexpectedError{Err: fmt.Errorf("标签改名级联写入：%w", err)}
		}
		// 投影按 user 全量刷新，事件只补发当前账本。
		if c.ref.ledgerID == ledgerID {
			affected = append(affected, c.ref)
		}
	}
	sort.Slice(affected, func(i, j int) bool {
		if affected[i].ledgerID != affected[j].ledgerID {
			return affected[i].ledgerID < affected[j].ledgerID
		}
		return affected[i].syncID < affected[j].syncID
	})
	return affected, nil
}

// reemitTransactions 依据更新后的投影行补发完整交易事件（供 rename / detach 使用）。
// 返回补发事件中的最大序号（无受影响交易时为 0）。
func reemitTransactions(ctx context.Context, tx *sql.Tx, refs []txRef, deviceID, actorID string, now time.Time) (int64, error) {
	var maxSeq int64
	for _, ref := range refs {
		row, _, found, err := readProjectionPayload(ctx, tx, txProjectionSpec(), ref.ledgerID, ref.syncID)
		if err != nil {
			return 0, &UnexpectedError{Err: err}
		}
		if !found {
			continue
		}
		item := txItemFromProjection(row)
		wire := txReemitWire(item)
		ledger := &ledgerRef{ID: ref.ledgerID, UserID: ref.userID, ExternalID: ref.ledgerExternalID}
		seq, err := emitTxUpsert(ctx, tx, ledger, ref.syncID, item, wire, deviceID, actorID, now)
		if err != nil {
			return 0, err
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq, nil
}

// UpdateTag 处理 PATCH /write/ledgers/{id}/tags/{tag_id}。
// 改名时级联刷新该用户所有账本的 tags_csv，并只对受影响交易补发事件。
func (e *Engine) UpdateTag(ctx context.Context, sc Scope, tagID string, payload map[string]any) (*CommitMeta, error) {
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
			rows, err := loadSpecRows(ctx, tx, tagProjectionSpec(), sc.UserID)
			if err != nil {
				return nil, err
			}
			before := make([]string, len(rows))
			for i, row := range rows {
				before[i] = stringValue(row["syncId"])
			}
			idx, row, found := findBySyncID(rows, tagID, "tag")
			if !found {
				return nil, &NotFoundError{Message: "Tag not found"}
			}
			if err := adoptLegacyEntitySyncID(ctx, tx, "user_tag_projection", "user_id", sc.UserID, "tag", before[idx], tagID); err != nil {
				return nil, err
			}
			oldName, _ := trimString(row["name"])
			name := oldName
			color := row["color"]
			if v, ok := payload["name"]; ok {
				n, ok := trimString(v)
				if !ok || n == "" {
					return nil, validationf("write validation failed: name is required")
				}
				if utf8.RuneCountInString(n) > 255 {
					return nil, validationf("write validation failed: name is too long")
				}
				if err := ensureTagNameUnique(ctx, tx, sc.UserID, n, tagID); err != nil {
					return nil, err
				}
				name = n
			}
			if v, ok := payload["color"]; ok {
				color = v
			}
			var affected []txRef
			if oldName != "" && name != "" && oldName != name {
				affected, err = renameCascadeTag(ctx, tx, sc.UserID, ledger.ID, tagID, oldName, name)
				if err != nil {
					return nil, err
				}
			}
			wire := tagWirePayload(tagID, name, color)
			// update wire 剔除值为 nil 的可选键；投影仍用完整 wire 写 NULL。
			wireOut := nonNilWire(wire)
			raw, err := encodeWirePayload(wireOut)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			change := store.Change{
				Scope:             store.ScopeUser,
				ScopeKey:          sc.UserID,
				UserID:            sc.UserID,
				EntityType:        "tag",
				EntitySyncID:      tagID,
				Action:            store.ActionUpsert,
				Payload:           raw,
				UpdatedAt:         now,
				UpdatedByDeviceID: new(sc.DeviceID),
				UpdatedByUserID:   new(sc.UserID),
			}
			seq, err := appendChange(ctx, tx, &change)
			if err != nil {
				return nil, err
			}
			if err := upsertProjectionRow(ctx, tx, tagProjectionSpec(), sc.UserID, sc.UserID, seq, tagID, wire, now); err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			if err := putEntity(ctx, tx, sc.UserID, "tag", tagID, wireOut, false, seq, now, sc.DeviceID); err != nil {
				return nil, err
			}
			// 引用方（transaction）在 tag 事件之后补发，保持 tag → transaction 顺序。
			reemitSeq, err := reemitTransactions(ctx, tx, affected, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			if reemitSeq > seq {
				seq = reemitSeq
			}
			id := tagID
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

// detachTagReferences 从该用户全部交易里摘除指定 tag：
//   - tag_sync_ids_json 数组里去掉该 sync_id（空 → NULL）
//   - tags_csv 按逗号分段精确去掉旧名（空 → NULL）
//
// 返回被改动的交易引用（排序后），由调用方在 tag delete 事件之后补发交易 upsert。
func detachTagReferences(ctx context.Context, tx *sql.Tx, userID, tagID, oldName string) ([]txRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ledger_id, sync_id, tags_csv, tag_sync_ids_json, user_id
		FROM read_tx_projection
		WHERE user_id = ? AND (
			tag_sync_ids_json LIKE ? OR
			tags_csv LIKE ?
		)`, userID, `%"`+tagID+`"%`, "%"+oldName+"%")
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("查标签引用：%w", err)}
	}
	type candidate struct {
		ref     txRef
		tagsCSV sql.NullString
		tagIDs  sql.NullString
	}
	var candidates []candidate
	for rows.Next() {
		var (
			ledgerID, syncID, owner string
			tagsCSV, tagIDs         sql.NullString
		)
		if err := rows.Scan(&ledgerID, &syncID, &tagsCSV, &tagIDs, &owner); err != nil {
			rows.Close()
			return nil, &UnexpectedError{Err: err}
		}
		candidates = append(candidates, candidate{
			ref:     txRef{ledgerID: ledgerID, syncID: syncID, userID: owner},
			tagsCSV: tagsCSV, tagIDs: tagIDs,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, &UnexpectedError{Err: err}
	}
	rows.Close()

	var affected []txRef
	for _, c := range candidates {
		changed := false
		newCSVVal := c.tagsCSV.String
		if c.tagsCSV.Valid && strings.TrimSpace(c.tagsCSV.String) != "" {
			kept := make([]string, 0, len(strings.Split(c.tagsCSV.String, ",")))
			for p := range strings.SplitSeq(c.tagsCSV.String, ",") {
				name := strings.TrimSpace(p)
				if name == "" {
					continue
				}
				if oldName != "" && name == oldName {
					changed = true
					continue
				}
				if !containsString(kept, name) {
					kept = append(kept, name)
				}
			}
			newCSVVal = strings.Join(kept, ",")
		}
		newIDsVal := c.tagIDs.String
		if c.tagIDs.Valid && strings.TrimSpace(c.tagIDs.String) != "" {
			var ids []any
			if err := json.Unmarshal([]byte(c.tagIDs.String), &ids); err == nil {
				remaining := make([]any, 0, len(ids))
				for _, item := range ids {
					if s, ok := item.(string); ok && s == tagID {
						changed = true
						continue
					}
					remaining = append(remaining, item)
				}
				if len(remaining) == 0 {
					newIDsVal = ""
				} else {
					b, err := pyjson.Dumps(remaining)
					if err != nil {
						return nil, &UnexpectedError{Err: fmt.Errorf("编码标签引用：%w", err)}
					}
					newIDsVal = string(b)
				}
			}
		}
		if !changed {
			continue
		}
		var csvArg, idsArg any
		if newCSVVal != "" {
			csvArg = newCSVVal
		}
		if newIDsVal != "" {
			idsArg = newIDsVal
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE read_tx_projection SET tags_csv = ?, tag_sync_ids_json = ?
			WHERE ledger_id = ? AND sync_id = ?`,
			csvArg, idsArg, c.ref.ledgerID, c.ref.syncID); err != nil {
			return nil, &UnexpectedError{Err: fmt.Errorf("摘除标签引用：%w", err)}
		}
		affected = append(affected, c.ref)
	}
	sort.Slice(affected, func(i, j int) bool {
		if affected[i].ledgerID != affected[j].ledgerID {
			return affected[i].ledgerID < affected[j].ledgerID
		}
		return affected[i].syncID < affected[j].syncID
	})
	return affected, nil
}

// DeleteTag 处理 DELETE /write/ledgers/{id}/tags/{tag_id}。
// 与上游 Web 写入的拒绝守卫不同，这里摘除交易侧引用（同步 push 的删除语义），
// 并在 tag delete 事件之后为受影响的交易补发 upsert 事件。
func (e *Engine) DeleteTag(ctx context.Context, sc Scope, tagID string) (*CommitMeta, error) {
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          map[string]any{},
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			rows, err := loadSpecRows(ctx, tx, tagProjectionSpec(), sc.UserID)
			if err != nil {
				return nil, err
			}
			before := make([]string, len(rows))
			for i, row := range rows {
				before[i] = stringValue(row["syncId"])
			}
			idx, row, found := findBySyncID(rows, tagID, "tag")
			if !found {
				return nil, &NotFoundError{Message: "Tag not found"}
			}
			if err := adoptLegacyEntitySyncID(ctx, tx, "user_tag_projection", "user_id", sc.UserID, "tag", before[idx], tagID); err != nil {
				return nil, err
			}
			oldName, _ := trimString(row["name"])
			affected, err := detachTagReferences(ctx, tx, sc.UserID, tagID, oldName)
			if err != nil {
				return nil, err
			}
			raw, err := emptyWirePayload()
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			change := store.Change{
				Scope:             store.ScopeUser,
				ScopeKey:          sc.UserID,
				UserID:            sc.UserID,
				EntityType:        "tag",
				EntitySyncID:      tagID,
				Action:            store.ActionDelete,
				Payload:           raw,
				UpdatedAt:         now,
				UpdatedByDeviceID: new(sc.DeviceID),
				UpdatedByUserID:   new(sc.UserID),
			}
			seq, err := appendChange(ctx, tx, &change)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM user_tag_projection WHERE user_id = ? AND sync_id = ?`, sc.UserID, tagID); err != nil {
				return nil, &UnexpectedError{Err: fmt.Errorf("删除标签投影：%w", err)}
			}
			if err := putEntity(ctx, tx, sc.UserID, "tag", tagID, map[string]any{}, true, seq, now, sc.DeviceID); err != nil {
				return nil, err
			}
			reemitSeq, err := reemitTransactions(ctx, tx, affected, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, err
			}
			if reemitSeq > seq {
				seq = reemitSeq
			}
			id := tagID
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

// collectBatchTagNames 合并条目自带 tags 与自动标签（按出现顺序去重）。
func collectBatchTagNames(item map[string]any, autoTagNames []string) []string {
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !containsString(out, name) {
			out = append(out, name)
		}
	}
	if normalized := normalizeTxTags(item["tags"]); normalized != nil {
		if s, ok := normalized.(string); ok {
			for part := range strings.SplitSeq(s, ",") {
				add(part)
			}
		}
	}
	for _, n := range autoTagNames {
		add(n)
	}
	return out
}

// ensureTagsForBatch 确保批量创建用到的 tag 名都有实体；缺失的先创建
// （创建事件先于交易事件发射），返回 name → syncID。
func ensureTagsForBatch(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, userID, deviceID string, items []map[string]any, autoTagNames []string, now time.Time) (map[string]string, error) {
	mapping := map[string]string{}
	lower := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT sync_id, name FROM user_tag_projection WHERE user_id = ? ORDER BY sync_id`, userID)
	if err != nil {
		return nil, &UnexpectedError{Err: err}
	}
	for rows.Next() {
		var id string
		var name sql.NullString
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, &UnexpectedError{Err: err}
		}
		trimmed := strings.TrimSpace(name.String)
		if trimmed == "" {
			continue
		}
		if _, exists := mapping[trimmed]; !exists {
			mapping[trimmed] = id
		}
		key := strings.ToLower(trimmed)
		if _, exists := lower[key]; !exists {
			lower[key] = id
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, &UnexpectedError{Err: err}
	}
	rows.Close()

	var needed []string
	for _, name := range autoTagNames {
		n := strings.TrimSpace(name)
		if n != "" && !containsString(needed, n) {
			needed = append(needed, n)
		}
	}
	for _, it := range items {
		for _, name := range collectBatchTagNames(it, nil) {
			if !containsString(needed, name) {
				needed = append(needed, name)
			}
		}
	}
	for _, name := range needed {
		if _, ok := mapping[name]; ok {
			continue
		}
		id, _, err := createTagInTx(ctx, tx, ledger, userID, deviceID, map[string]any{"name": name}, now)
		if err != nil {
			if _, ok := errors.AsType[*ValidationError](err); ok {
				if existing, ok := lower[strings.ToLower(name)]; ok {
					mapping[name] = existing
					continue
				}
			}
			return nil, err
		}
		mapping[name] = id
		lower[strings.ToLower(name)] = id
	}
	return mapping, nil
}
