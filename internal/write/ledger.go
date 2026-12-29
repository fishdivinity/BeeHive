package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

func normalizeLedgerCurrency(raw any) string {
	value := ""
	if raw != nil {
		value = strings.ToUpper(strings.TrimSpace(stringValue(raw)))
	}
	if value == "" {
		return "CNY"
	}
	r := []rune(value)
	if len(r) > 16 {
		value = string(r[:16])
	}
	return value
}

func normalizeLedgerName(raw any) (string, error) {
	value := ""
	if raw != nil {
		value = strings.TrimSpace(stringValue(raw))
	}
	if value == "" {
		return "", validationf("Ledger name is required")
	}
	r := []rune(value)
	if len(r) > 255 {
		value = string(r[:255])
	}
	return value, nil
}

// NormalizeLedgerName 供 HTTP handler 在幂等查找前共享同一归一化规则。
func NormalizeLedgerName(raw any) (string, error) { return normalizeLedgerName(raw) }

// NormalizeLedgerCurrency 供 HTTP handler 在幂等查找前共享同一归一化规则。
func NormalizeLedgerCurrency(raw any) string { return normalizeLedgerCurrency(raw) }

// CreateLedger handles POST /write/ledgers. Creates the ledger owner membership
// and emits one ledger entity change in the same transaction.
func (e *Engine) CreateLedger(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	res, err := e.execute(ctx, execRequest{
		scope:      sc,
		payload:    payload,
		strictBase: false,
		skipLedger: true,
		newResult:  func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, _ *ledgerRef, now time.Time) (replayable, error) {
			var externalID string
			if raw, has := payload["ledger_id"]; has && raw != nil {
				externalID = strings.TrimSpace(stringValue(raw))
			} else {
				externalID = newSyncID("ledger")
			}
			if externalID == "" {
				return nil, validationf("Ledger id is required")
			}
			if len([]rune(externalID)) > 128 {
				return nil, validationf("write validation failed: ledger id is too long")
			}
			var existing string
			err := tx.QueryRowContext(ctx, `
				SELECT id FROM ledgers WHERE user_id = ? AND external_id = ? LIMIT 1`,
				sc.UserID, externalID).Scan(&existing)
			if err == nil {
				return nil, &ConflictError{Message: "Ledger already exists"}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, &UnexpectedError{Err: fmt.Errorf("查已有账本：%w", err)}
			}
			name, err := normalizeLedgerName(payload["ledger_name"])
			if err != nil {
				return nil, err
			}
			currency := normalizeLedgerCurrency(payload["currency"])
			if _, has := payload["currency"]; !has {
				currency = "CNY"
			}
			monthStartDay := int64(1)
			if raw, has := payload["month_start_day"]; has && raw != nil {
				n, ok := intValue(raw)
				if !ok || n < 1 || n > 28 {
					return nil, validationf("write validation failed: month_start_day out of range")
				}
				monthStartDay = n
			}
			internalID := newSyncID("ldg")
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				internalID, sc.UserID, externalID, name, currency, monthStartDay, store.FormatTime(now)); err != nil {
				return nil, &UnexpectedError{Err: fmt.Errorf("创建账本：%w", err)}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
				VALUES (?, ?, 'owner', ?)`, internalID, sc.UserID, store.FormatTime(now)); err != nil {
				return nil, &UnexpectedError{Err: fmt.Errorf("创建账本成员：%w", err)}
			}
			wire := map[string]any{
				"ledgerName":    name,
				"currency":      currency,
				"monthStartDay": monthStartDay,
			}
			raw, err := encodeWirePayload(wire)
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			lid := internalID
			seq, err := appendChange(ctx, tx, &store.Change{
				Scope:             store.ScopeLedger,
				ScopeKey:          internalID,
				LedgerID:          &lid,
				UserID:            sc.UserID,
				EntityType:        "ledger",
				EntitySyncID:      externalID,
				Action:            store.ActionUpsert,
				Payload:           raw,
				UpdatedAt:         now,
				UpdatedByDeviceID: new(sc.DeviceID),
				UpdatedByUserID:   new(sc.UserID),
			})
			if err != nil {
				return nil, err
			}
			if err := putEntity(ctx, tx, internalID, "ledger", externalID, wire, false, seq, now, sc.DeviceID); err != nil {
				return nil, err
			}
			id := externalID
			return &CommitMeta{
				LedgerID:        externalID,
				BaseChangeID:    0,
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

// UpdateLedgerMeta handles PATCH /write/ledgers/{id}/meta.
func (e *Engine) UpdateLedgerMeta(ctx context.Context, sc Scope, payload map[string]any) (*CommitMeta, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	// 汇率取数在写锁/写事务之外预取（TTL 缓存 + 可选 provider 刷新）。
	prefetchedRates := map[string]float64{}
	if raw, ok := payload["currency"]; ok {
		newCurrency := normalizeLedgerCurrency(raw)
		if oldCurrency, found := e.currentLedgerCurrency(ctx, sc.UserID, sc.LedgerExternalID); found && newCurrency != oldCurrency {
			if e.rateLookup != nil {
				if ratesMap, err := e.rateLookup.Rates(ctx, newCurrency); err == nil {
					prefetchedRates = ratesMap
				}
			} else {
				prefetchedRates = e.rateLoader.GetRates(ctx, newCurrency)
			}
		}
	}
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          payload,
		strictBase:       true,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			var (
				oldName, oldCurrency sql.NullString
				oldMonth             sql.NullInt64
			)
			if err := tx.QueryRowContext(ctx, `
				SELECT name, currency, month_start_day FROM ledgers WHERE id = ?`, ledger.ID).Scan(
				&oldName, &oldCurrency, &oldMonth); err != nil {
				return nil, &UnexpectedError{Err: fmt.Errorf("读账本元信息：%w", err)}
			}
			_ = oldName
			currentName := strings.TrimSpace(oldName.String)
			currentCurrency := strings.ToUpper(strings.TrimSpace(oldCurrency.String))
			if currentCurrency == "" {
				currentCurrency = "CNY"
			}
			currentMonth := int64(1)
			if oldMonth.Valid && oldMonth.Int64 > 0 {
				currentMonth = oldMonth.Int64
			}
			oldCurrencyUpper := currentCurrency

			hasName := false
			newName := currentName
			if v, ok := payload["ledger_name"]; ok {
				normalized, err := normalizeLedgerName(v)
				if err != nil {
					return nil, err
				}
				hasName = true
				newName = normalized
			}
			hasCurrency := false
			newCurrency := currentCurrency
			if v, ok := payload["currency"]; ok {
				hasCurrency = true
				newCurrency = normalizeLedgerCurrency(v)
			}
			hasMonth := false
			newMonth := currentMonth
			if v, ok := payload["month_start_day"]; ok && v != nil {
				n, valid := intValue(v)
				if !valid || n < 1 || n > 28 {
					return nil, validationf("write validation failed: month_start_day out of range")
				}
				hasMonth = true
				newMonth = n
			}
			recalcRates := prefetchedRates
			if hasName || hasCurrency || hasMonth {
				if _, err := tx.ExecContext(ctx, `
					UPDATE ledgers SET name = ?, currency = ?, month_start_day = ? WHERE id = ?`,
					newName, newCurrency, newMonth, ledger.ID); err != nil {
					return nil, &UnexpectedError{Err: fmt.Errorf("更新账本元信息：%w", err)}
				}
			}
			var maxSeq int64
			if hasName || hasCurrency || hasMonth {
				wire := map[string]any{
					"ledgerName":    newName,
					"currency":      newCurrency,
					"monthStartDay": newMonth,
				}
				raw, err := encodeWirePayload(wire)
				if err != nil {
					return nil, &UnexpectedError{Err: err}
				}
				lid := ledger.ID
				seq, err := appendChange(ctx, tx, &store.Change{
					Scope:             store.ScopeLedger,
					ScopeKey:          ledger.ID,
					LedgerID:          &lid,
					UserID:            ledger.UserID,
					EntityType:        "ledger",
					EntitySyncID:      ledger.ExternalID,
					Action:            store.ActionUpsert,
					Payload:           raw,
					UpdatedAt:         now,
					UpdatedByDeviceID: new(sc.DeviceID),
					UpdatedByUserID:   new(sc.UserID),
				})
				if err != nil {
					return nil, err
				}
				if err := putEntity(ctx, tx, ledger.ID, "ledger", ledger.ExternalID, wire, false, seq, now, sc.DeviceID); err != nil {
					return nil, err
				}
				maxSeq = seq
			}
			if hasCurrency && newCurrency != oldCurrencyUpper {
				seq, err := recalcLedgerTransactionsTx(ctx, tx, ledger, oldCurrencyUpper, newCurrency, recalcRates, sc.DeviceID, sc.UserID, now)
				if err != nil {
					return nil, err
				}
				if seq > maxSeq {
					maxSeq = seq
				}
			}
			if maxSeq == 0 {
				latest, err := latestLedgerChangeID(ctx, tx, ledger.ID)
				if err != nil {
					return nil, err
				}
				maxSeq = latest
			}
			id := ledger.ExternalID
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

const ledgerRecalcBatchSize = 200

// recalcLedgerTransactionsTx 按 sync_id 升序分批读取交易并重算币种/本位金额。
// 每批读取并关闭游标后才写回，避免边扫表边更新；内存上限为单批行数，其余语义
// （变更事件顺序、跳过未变化行、updatedBy 字段保留）与逐笔重发保持一致。
func recalcLedgerTransactionsTx(
	ctx context.Context, tx *sql.Tx, ledger *ledgerRef,
	oldCurrency, newCurrency string, recalcRates map[string]float64,
	deviceID, actorID string, now time.Time,
) (int64, error) {
	var maxSeq int64
	lastSyncID := ""
	first := true
	for {
		var (
			rows *sql.Rows
			err  error
		)
		if first {
			rows, err = tx.QueryContext(ctx, `
				SELECT sync_id, tx_type, amount, happened_at, note,
					category_sync_id, category_name, category_kind,
					account_sync_id, account_name, from_account_sync_id, from_account_name,
					to_account_sync_id, to_account_name, tags_csv, tag_sync_ids_json,
					attachments_json, tx_index, created_by_user_id, last_edited_by_user_id,
					exclude_from_stats, exclude_from_budget, currency_code, native_amount
				FROM read_tx_projection WHERE ledger_id = ?
				ORDER BY sync_id ASC LIMIT ?`, ledger.ID, ledgerRecalcBatchSize)
		} else {
			rows, err = tx.QueryContext(ctx, `
				SELECT sync_id, tx_type, amount, happened_at, note,
					category_sync_id, category_name, category_kind,
					account_sync_id, account_name, from_account_sync_id, from_account_name,
					to_account_sync_id, to_account_name, tags_csv, tag_sync_ids_json,
					attachments_json, tx_index, created_by_user_id, last_edited_by_user_id,
					exclude_from_stats, exclude_from_budget, currency_code, native_amount
				FROM read_tx_projection WHERE ledger_id = ? AND sync_id > ?
				ORDER BY sync_id ASC LIMIT ?`, ledger.ID, lastSyncID, ledgerRecalcBatchSize)
		}
		if err != nil {
			return 0, &UnexpectedError{Err: fmt.Errorf("查账本交易重算：%w", err)}
		}
		batch := make([]map[string]any, 0, ledgerRecalcBatchSize)
		batchLastID := lastSyncID
		for rows.Next() {
			var (
				syncID, txType, happenedAt                 string
				amount                                     float64
				note, catID, catName, catKind              sql.NullString
				accID, accName, fromID, fromName           sql.NullString
				toID, toName, tagsCSV, tagIDs, attachments sql.NullString
				createdBy, editedBy, currencyCode          sql.NullString
				nativeAmount                               sql.NullFloat64
				txIndex, exStats, exBudget                 int64
			)
			if err := rows.Scan(&syncID, &txType, &amount, &happenedAt, &note,
				&catID, &catName, &catKind, &accID, &accName, &fromID, &fromName,
				&toID, &toName, &tagsCSV, &tagIDs, &attachments, &txIndex,
				&createdBy, &editedBy, &exStats, &exBudget, &currencyCode, &nativeAmount); err != nil {
				rows.Close()
				return 0, &UnexpectedError{Err: err}
			}
			row := map[string]any{
				"syncId": syncID, "type": txType, "amount": amount, "happenedAt": happenedAt,
				"excludeFromStats": exStats != 0, "excludeFromBudget": exBudget != 0,
			}
			setNull := func(k string, v sql.NullString) {
				if v.Valid {
					row[k] = v.String
				}
			}
			setNull("note", note)
			setNull("categoryId", catID)
			setNull("categoryName", catName)
			setNull("categoryKind", catKind)
			setNull("accountId", accID)
			setNull("accountName", accName)
			setNull("fromAccountId", fromID)
			setNull("fromAccountName", fromName)
			setNull("toAccountId", toID)
			setNull("toAccountName", toName)
			setNull("tags", tagsCSV)
			if tagIDs.Valid && tagIDs.String != "" {
				row["tagIds"] = jsonAnyValue(tagIDs.String)
			}
			if attachments.Valid && attachments.String != "" {
				row["attachments"] = jsonAnyValue(attachments.String)
			}
			if txIndex != 0 {
				row["txIndex"] = txIndex
			}
			setNull("createdByUserId", createdBy)
			setNull("updatedByUserId", editedBy)
			setNull("currencyCode", currencyCode)
			if nativeAmount.Valid {
				row["nativeAmount"] = nativeAmount.Float64
			}
			batch = append(batch, row)
			batchLastID = syncID
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, &UnexpectedError{Err: err}
		}
		rows.Close()
		for _, row := range batch {
			item := txItemFromProjection(row)
			oldCCItem, _ := item["currencyCode"].(string)
			oldCCItem = strings.ToUpper(strings.TrimSpace(oldCCItem))
			oldNative, hasOldNative := item["nativeAmount"].(float64)
			amount := looseFloat(item["amount"], 0)
			cc := oldCCItem
			if cc == "" {
				cc = oldCurrency
			}
			newItem := cloneMap(item)
			newCC := oldCCItem
			if cc == newCurrency {
				newItem["nativeAmount"] = amount
			} else {
				newItem["currencyCode"] = cc
				newCC = cc
				rate := recalcRates[cc]
				if rate > 0 {
					newItem["nativeAmount"] = amount / rate
				} else {
					newItem["nativeAmount"] = amount
				}
			}
			newNative, _ := newItem["nativeAmount"].(float64)
			if oldCCItem == newCC && hasOldNative && oldNative == newNative {
				continue
			}
			syncID := stringValue(newItem["syncId"])
			wire := txReemitWire(newItem)
			raw, err := encodeWirePayload(wire)
			if err != nil {
				return 0, &UnexpectedError{Err: fmt.Errorf("编码交易重算变更：%w", err)}
			}
			lid := ledger.ID
			seq, err := appendChange(ctx, tx, &store.Change{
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
			})
			if err != nil {
				return 0, err
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE read_tx_projection SET currency_code = ?, native_amount = ?, source_change_id = ?
				WHERE ledger_id = ? AND sync_id = ?`, newCC, newNative, seq, ledger.ID, syncID)
			if err != nil {
				return 0, &UnexpectedError{Err: fmt.Errorf("更新交易重算投影：%w", err)}
			}
			if affected, err := res.RowsAffected(); err != nil {
				return 0, &UnexpectedError{Err: err}
			} else if affected != 1 {
				return 0, &UnexpectedError{Err: fmt.Errorf("更新交易重算投影：sync_id=%s 影响 %d 行", syncID, affected)}
			}
			if err := putEntity(ctx, tx, ledger.ID, "transaction", syncID, wire, false, seq, now, deviceID); err != nil {
				return 0, err
			}
			if seq > maxSeq {
				maxSeq = seq
			}
		}
		if len(batch) < ledgerRecalcBatchSize {
			break
		}
		first = false
		lastSyncID = batchLastID
	}
	return maxSeq, nil
}

// currentLedgerCurrency 在读事务里取调用方 owner 可见账本的当前币种。
func (e *Engine) currentLedgerCurrency(ctx context.Context, userID, ledgerExternalID string) (string, bool) {
	var currency sql.NullString
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT l.currency FROM ledgers l
			JOIN ledger_members lm ON lm.ledger_id = l.id
			WHERE l.external_id = ? AND lm.user_id = ? AND lm.role = 'owner'
			ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
			LIMIT 1`, ledgerExternalID, userID, userID).Scan(&currency)
	})
	if err != nil || !currency.Valid {
		return "", false
	}
	value := strings.ToUpper(strings.TrimSpace(currency.String))
	if value == "" {
		value = "CNY"
	}
	return value, true
}

// nameOrRaw lets Scan accept NULL into a NullString pointer.
func nameOrRaw(dst *sql.NullString) any { return dst }

// DeleteLedger handles DELETE /write/ledgers/{id}: tombstone + projection
// truncate + member/attachment/history cleanup while retaining the ledger row.
func (e *Engine) DeleteLedger(ctx context.Context, sc Scope) (*CommitMeta, error) {
	var unlinkPaths []string
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		payload:          map[string]any{},
		strictBase:       false,
		newResult:        func() replayable { return &CommitMeta{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			rows, err := tx.QueryContext(ctx, `
				SELECT storage_path FROM attachment_files
				WHERE ledger_id = ? AND attachment_kind = 'transaction'`, ledger.ID)
			if err != nil {
				return nil, &UnexpectedError{Err: fmt.Errorf("查账本附件：%w", err)}
			}
			for rows.Next() {
				var p sql.NullString
				if err := rows.Scan(&p); err != nil {
					rows.Close()
					return nil, &UnexpectedError{Err: err}
				}
				if p.Valid && strings.TrimSpace(p.String) != "" {
					unlinkPaths = append(unlinkPaths, p.String)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, &UnexpectedError{Err: err}
			}
			rows.Close()
			raw, err := emptyWirePayload()
			if err != nil {
				return nil, &UnexpectedError{Err: err}
			}
			lid := ledger.ID
			seq, err := appendChange(ctx, tx, &store.Change{
				Scope:             store.ScopeLedger,
				ScopeKey:          ledger.ID,
				LedgerID:          &lid,
				UserID:            ledger.UserID,
				EntityType:        "ledger_snapshot",
				EntitySyncID:      ledger.ExternalID,
				Action:            store.ActionDelete,
				Payload:           raw,
				UpdatedAt:         now,
				UpdatedByDeviceID: new(sc.DeviceID),
				UpdatedByUserID:   new(sc.UserID),
			})
			if err != nil {
				return nil, err
			}
			for _, q := range []string{
				`DELETE FROM read_tx_projection WHERE ledger_id = ?`,
				`DELETE FROM read_budget_projection WHERE ledger_id = ?`,
				`DELETE FROM ledger_members WHERE ledger_id = ? AND user_id != ?`,
				`DELETE FROM attachment_files WHERE ledger_id = ? AND attachment_kind = 'transaction'`,
				`DELETE FROM change_log WHERE ledger_id = ? AND seq != ?`,
				`DELETE FROM entity WHERE scope_key = ?`,
			} {
				var args []any
				switch {
				case strings.Contains(q, "read_tx_projection"), strings.Contains(q, "read_budget_projection"):
					args = []any{ledger.ID}
				case strings.Contains(q, "ledger_members"):
					args = []any{ledger.ID, sc.UserID}
				case strings.Contains(q, "attachment_files"):
					args = []any{ledger.ID}
				case strings.Contains(q, "change_log"):
					args = []any{ledger.ID, seq}
				default:
					args = []any{ledger.ID}
				}
				if _, err := tx.ExecContext(ctx, q, args...); err != nil {
					return nil, &UnexpectedError{Err: fmt.Errorf("清理账本：%w", err)}
				}
			}
			if err := putEntity(ctx, tx, ledger.ID, "ledger_snapshot", ledger.ExternalID, map[string]any{}, true, seq, now, sc.DeviceID); err != nil {
				return nil, err
			}
			id := ledger.ExternalID
			return &CommitMeta{
				LedgerID:        ledger.ExternalID,
				BaseChangeID:    0,
				NewChangeID:     seq,
				ServerTimestamp: formatISO(now),
				EntityID:        &id,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if meta, ok := res.(*CommitMeta); ok && !meta.IdempotencyReplayed {
		for _, p := range unlinkPaths {
			cleanupAttachmentFile(e.logger, sc.LedgerExternalID, p, e.attachmentDir, e.attachmentStorageRoot)
		}
	}
	return res.(*CommitMeta), nil
}

// cleanupAttachmentFile 在 DB commit 后删除物理附件并向上清理空目录；
// 失败只记 warning，不回滚已提交的 DB 删除。有存储根时只删除根内普通文件，
// 根外路径、末级符号链接与非普通文件一律跳过；空根参数分支仅供低层单元测试
// 保留旧的直接删除行为，引擎构造时已把空配置解析为默认附件根。
func cleanupAttachmentFile(logger *slog.Logger, ledgerExternal, rawPath, storageDir, storageRoot string) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return
	}
	if logger == nil {
		logger = loggingring.Named(slog.Default(), loggingring.NameWrite)
	}
	parentRoot := strings.TrimSpace(storageRoot)
	if parentRoot == "" {
		parentRoot = strings.TrimSpace(storageDir)
	}
	var target string
	if parentRoot == "" {
		info, err := os.Lstat(rawPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logger.Warn("delete_ledger unlink failed", "ledger", ledgerExternal, "path", rawPath, "error", err)
			}
			return
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			logger.Warn("delete_ledger unlink skipped: path outside storage root",
				"ledger", ledgerExternal, "path", rawPath, "error", "not a regular file")
			return
		}
		target = rawPath
	} else {
		resolved, _, err := attach.StatStorageFile(parentRoot, rawPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			logger.Warn("delete_ledger unlink skipped: path outside storage root",
				"ledger", ledgerExternal, "path", rawPath, "root", parentRoot, "error", err)
			return
		}
		target = resolved
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("delete_ledger unlink failed", "ledger", ledgerExternal, "path", rawPath, "error", err)
		return
	}
	if parentRoot != "" {
		removeEmptyParents(target, parentRoot)
	}
}

// removeEmptyParents 向上删除空目录直到 storageDir 根（不删根、不越界、非空即停）。
func removeEmptyParents(filePath, storageDir string) {
	if strings.TrimSpace(storageDir) == "" || filePath == "" {
		return
	}
	root, err := filepath.Abs(storageDir)
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	parent, err := filepath.Abs(filepath.Dir(filePath))
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		parent = resolved
	}
	for {
		rel, err := filepath.Rel(root, parent)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}
