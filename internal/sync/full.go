package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// Full 返回账本全量同步快照（含按权限裁切后的变更与附件引用）。
func (e *Engine) Full(ctx context.Context, userID, ledgerExternalID string) (*FullResponse, error) {
	now := e.now()
	resp := &FullResponse{LedgerID: ledgerExternalID}
	var (
		maskRef      *LedgerRef
		maskVersion  int64
		maskChangeID int64
		maskOwner    string
		needMask     bool
	)
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		access, err := e.access.LedgersForUserTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		latest, err := maxCursorFor(ctx, tx, access, userID)
		if err != nil {
			return err
		}
		resp.LatestCursor = latest
		ref, err := e.access.LedgerByExternalIDTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		if ref == nil {
			return nil
		}
		var lastSnapshotAction sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT action FROM change_log
			WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
			ORDER BY seq DESC LIMIT 1`, ref.ID).Scan(&lastSnapshotAction)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("读账本 tombstone：%w", err)
		}
		if lastSnapshotAction.Valid && lastSnapshotAction.String == ActionDelete {
			return nil
		}
		var ledgerChangeID int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM change_log WHERE ledger_id = ?`, ref.ID).Scan(&ledgerChangeID); err != nil {
			return fmt.Errorf("读账本最新序号：%w", err)
		}
		if ledgerChangeID == 0 {
			return nil
		}
		// 账户/分类/标签来自 owner 的 user-scope 投影；共享账本的 editor 调用时
		// 也必须把 owner 的 user-scope 版本纳入缓存判定（上游 full.py:60-65）。
		var ownerUserCursor int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM change_log
			WHERE scope = 'user' AND user_id = ?`, ref.UserID).Scan(&ownerUserCursor); err != nil {
			return fmt.Errorf("读账本 owner 用户全局 cursor：%w", err)
		}
		cacheVersion := max(ownerUserCursor, ledgerChangeID)
		isOwner := ref.Role == "owner"
		// 缓存同时以 owner 身份与版本为界：所有权转移不写 change_log，同 version
		// 下新旧 owner 的 user-scope 视图不同，不能复用旧 owner 的条目或脱敏副本。
		if cachedChangeID, ownerContent, maskedContent, ok := e.snapshotCache.get(ref.ID, ref.UserID, cacheVersion); ok {
			if isOwner {
				resp.Snapshot = newFullSnapshot(ref, cachedChangeID, ownerContent, now)
				return nil
			}
			if maskedContent != "" {
				resp.Snapshot = newFullSnapshot(ref, cachedChangeID, maskedContent, now)
				return nil
			}
			maskRef, maskVersion, maskChangeID, maskOwner, needMask =
				ref, cacheVersion, cachedChangeID, ownerContent, true
			return nil
		}
		snapshot, err := buildSnapshot(ctx, tx, ref)
		if err != nil {
			return err
		}
		// 快照是服务端生成、需要保持字段插入序的完整文档，不是实体载荷字节；
		// 实体载荷的编解码边界只包 change_log/entity 的载荷。
		opts := pyjson.DefaultOptions()
		opts.EnsureASCII = false
		content, err := pyjson.Marshal(snapshot, opts)
		if err != nil {
			return fmt.Errorf("序列化快照：%w", err)
		}
		contentText := string(content)
		e.snapshotCache.put(ref.ID, ref.UserID, cacheVersion, ledgerChangeID, contentText)
		if isOwner {
			resp.Snapshot = newFullSnapshot(ref, ledgerChangeID, contentText, now)
			return nil
		}
		maskRef, maskVersion, maskChangeID, maskOwner, needMask =
			ref, cacheVersion, ledgerChangeID, contentText, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if needMask {
		masked, err := maskSnapshotInitialBalances(maskOwner)
		if err != nil {
			return nil, fmt.Errorf("脱敏共享快照：%w", err)
		}
		// 脱敏副本按 (ledger, owner, version) 单独缓存；只有同 owner 同版本
		// 同 changeID 的 owner 条目仍在时才会写入，避免与并发重建或所有权转移混用。
		e.snapshotCache.putMasked(maskRef.ID, maskRef.UserID, maskVersion, maskChangeID, masked)
		resp.Snapshot = newFullSnapshot(maskRef, maskChangeID, masked, now)
	}
	return resp, nil
}

// maskSnapshotInitialBalances 对非 owner 成员隐藏账户期初余额。缓存只保存
// owner 视图，脱敏后的副本绝不回写缓存。
func maskSnapshotInitialBalances(content string) (string, error) {
	parsed, err := pyjson.DecodeOrdered([]byte(content))
	if err != nil {
		return "", err
	}
	root, ok := parsed.(pyjson.Object)
	if !ok {
		return "", fmt.Errorf("快照顶层不是对象")
	}
	accountsAny, ok := root.Get("accounts")
	if !ok {
		return content, nil
	}
	accounts, ok := accountsAny.([]any)
	if !ok {
		return content, nil
	}
	for i, raw := range accounts {
		account, ok := raw.(pyjson.Object)
		if !ok {
			continue
		}
		account.Set("initialBalance", 0.0)
		accounts[i] = account
	}
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	out, err := pyjson.Marshal(root, opts)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// newFullSnapshot 每次响应新建外层包装与 payload map（对齐上游每次
// SyncChangeOut(..., updated_at=datetime.now(timezone.utc))），缓存的 content 不可变。
func newFullSnapshot(ref *LedgerRef, changeID int64, content string, now time.Time) *FullSnapshot {
	return &FullSnapshot{
		ChangeID:     changeID,
		LedgerID:     ref.ExternalID,
		EntityType:   "ledger_snapshot",
		EntitySyncID: ref.ExternalID,
		Action:       ActionUpsert,
		Payload: map[string]any{
			"content":  content,
			"metadata": map[string]any{"source": "lazy_rebuild"},
		},
		UpdatedAt:         formatTimestamp(now),
		UpdatedByDeviceID: nil,
	}
}

func maxCursorFor(ctx context.Context, tx *sql.Tx, ledgers []LedgerRef, userID string) (int64, error) {
	var maxSeq int64
	if len(ledgers) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ledgers)), ",")
		args := make([]any, 0, len(ledgers))
		for _, lg := range ledgers {
			args = append(args, lg.ID)
		}
		var ledgerMax sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT MAX(seq) FROM change_log WHERE scope = 'ledger' AND ledger_id IN (`+placeholders+`)`,
			args...).Scan(&ledgerMax); err != nil {
			return 0, fmt.Errorf("读账本最大 cursor：%w", err)
		}
		if ledgerMax.Valid {
			maxSeq = ledgerMax.Int64
		}
	}
	var userMax sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(seq) FROM change_log WHERE scope = 'user' AND user_id = ?`, userID).Scan(&userMax); err != nil {
		return 0, fmt.Errorf("读用户全局最大 cursor：%w", err)
	}
	if userMax.Valid && userMax.Int64 > maxSeq {
		maxSeq = userMax.Int64
	}
	return maxSeq, nil
}

func buildSnapshot(ctx context.Context, tx *sql.Tx, ledger *LedgerRef) (pyjson.Object, error) {
	items, err := buildSnapshotItems(ctx, tx, ledger.ID)
	if err != nil {
		return nil, err
	}
	accounts, err := buildSnapshotAccounts(ctx, tx, ledger.UserID)
	if err != nil {
		return nil, err
	}
	categories, err := buildSnapshotCategories(ctx, tx, ledger.UserID)
	if err != nil {
		return nil, err
	}
	tags, err := buildSnapshotTags(ctx, tx, ledger.UserID)
	if err != nil {
		return nil, err
	}
	budgets, err := buildSnapshotBudgets(ctx, tx, ledger)
	if err != nil {
		return nil, err
	}
	ledgerName := ledger.Name
	if ledgerName == "" {
		ledgerName = ledger.ExternalID
	}
	currency := ledger.Currency
	if currency == "" {
		currency = "CNY"
	}
	monthStartDay := ledger.MonthStartDay
	if monthStartDay == 0 {
		monthStartDay = 1
	}
	// 字段插入序对齐上游 snapshot_builder.build。
	out := pyjson.Object{}
	out.Set("ledgerSyncId", ledger.ExternalID)
	out.Set("ledgerName", ledgerName)
	out.Set("currency", currency)
	out.Set("monthStartDay", monthStartDay)
	out.Set("count", len(items))
	out.Set("items", items)
	out.Set("accounts", accounts)
	out.Set("categories", categories)
	out.Set("tags", tags)
	out.Set("budgets", budgets)
	return out, nil
}

func buildSnapshotItems(ctx context.Context, tx *sql.Tx, ledgerID string) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, tx_type, amount, happened_at, note,
			category_sync_id, category_name, category_kind,
			account_sync_id, account_name, from_account_sync_id, from_account_name,
			to_account_sync_id, to_account_name, tags_csv, tag_sync_ids_json,
			attachments_json, tx_index, created_by_user_id, currency_code,
			native_amount, exclude_from_stats, exclude_from_budget
		FROM read_tx_projection WHERE ledger_id = ?
		ORDER BY happened_at DESC, tx_index DESC`, ledgerID)
	if err != nil {
		return nil, fmt.Errorf("读交易快照：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]any, 0)
	for rows.Next() {
		var (
			syncID, txType, happenedAt                     string
			amount                                         float64
			note, catID, catName, catKind                  sql.NullString
			accID, accName, fromID, fromName, toID, toName sql.NullString
			tagsCSV, tagIDs, attachments                   sql.NullString
			txIndex, excludeStats, excludeBudget           int64
			createdBy, currencyCode                        sql.NullString
			nativeAmount                                   sql.NullFloat64
		)
		if err := rows.Scan(&syncID, &txType, &amount, &happenedAt, &note,
			&catID, &catName, &catKind, &accID, &accName, &fromID, &fromName,
			&toID, &toName, &tagsCSV, &tagIDs, &attachments, &txIndex, &createdBy,
			&currencyCode, &nativeAmount, &excludeStats, &excludeBudget); err != nil {
			return nil, fmt.Errorf("扫描交易快照：%w", err)
		}
		happened := happenedAt
		if t, err := parseStoredTime(happenedAt); err == nil {
			happened = formatTimestamp(t)
		}
		item := pyjson.Object{}
		item.Set("syncId", syncID)
		item.Set("type", txType)
		item.Set("amount", amount)
		item.Set("happenedAt", happened)
		item.Set("excludeFromStats", excludeStats != 0)
		item.Set("excludeFromBudget", excludeBudget != 0)
		if note.Valid {
			item.Set("note", note.String)
		}
		setNonEmpty := func(key string, v sql.NullString) {
			if v.Valid && v.String != "" {
				item.Set(key, v.String)
			}
		}
		setNonEmpty("categoryId", catID)
		setNonEmpty("categoryName", catName)
		setNonEmpty("categoryKind", catKind)
		setNonEmpty("accountId", accID)
		setNonEmpty("accountName", accName)
		setNonEmpty("fromAccountId", fromID)
		setNonEmpty("fromAccountName", fromName)
		setNonEmpty("toAccountId", toID)
		setNonEmpty("toAccountName", toName)
		setNonEmpty("tags", tagsCSV)
		if tagIDs.Valid && tagIDs.String != "" {
			if parsed, err := pyjson.DecodeOrdered([]byte(tagIDs.String)); err == nil {
				if ids, ok := parsed.([]any); ok && len(ids) > 0 {
					item.Set("tagIds", ids)
				}
			}
		}
		if attachments.Valid && attachments.String != "" {
			if parsed, err := pyjson.DecodeOrdered([]byte(attachments.String)); err == nil {
				if atts, ok := parsed.([]any); ok && len(atts) > 0 {
					item.Set("attachments", atts)
				}
			}
		}
		if txIndex != 0 {
			item.Set("txIndex", txIndex)
		}
		setNonEmpty("createdByUserId", createdBy)
		setNonEmpty("currencyCode", currencyCode)
		if nativeAmount.Valid {
			item.Set("nativeAmount", nativeAmount.Float64)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func buildSnapshotAccounts(ctx context.Context, tx *sql.Tx, userID string) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, account_type, currency, initial_balance, note,
			credit_limit, billing_day, payment_due_day, billing_day_rule, bank_name, card_last_four, hidden,
			exclude_from_total
		FROM user_account_projection WHERE user_id = ?`, userID)
	if err != nil {
		return nil, fmt.Errorf("读账户快照：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]any, 0)
	for rows.Next() {
		var (
			syncID                        string
			name, accType, currency, note sql.NullString
			initBalance, creditLimit      sql.NullFloat64
			billingDay, paymentDueDay     sql.NullInt64
			bankName, cardLastFour        sql.NullString
			billingDayRule                sql.NullString
			hidden, excludeFromTotal      int64
		)
		if err := rows.Scan(&syncID, &name, &accType, &currency, &initBalance, &note,
			&creditLimit, &billingDay, &paymentDueDay, &billingDayRule, &bankName, &cardLastFour, &hidden,
			&excludeFromTotal); err != nil {
			return nil, fmt.Errorf("扫描账户快照：%w", err)
		}
		nameVal := ""
		if name.Valid {
			nameVal = name.String
		}
		acc := pyjson.Object{}
		acc.Set("syncId", syncID)
		acc.Set("name", nameVal)
		setNonEmpty := func(key string, v sql.NullString) {
			if v.Valid && v.String != "" {
				acc.Set(key, v.String)
			}
		}
		setNonEmpty("type", accType)
		setNonEmpty("currency", currency)
		if initBalance.Valid {
			acc.Set("initialBalance", initBalance.Float64)
		}
		setNonEmpty("note", note)
		if creditLimit.Valid {
			acc.Set("creditLimit", creditLimit.Float64)
		}
		if billingDay.Valid {
			acc.Set("billingDay", billingDay.Int64)
		}
		if paymentDueDay.Valid {
			acc.Set("paymentDueDay", paymentDueDay.Int64)
		}
		setNonEmpty("billingDayRule", billingDayRule)
		setNonEmpty("bankName", bankName)
		setNonEmpty("cardLastFour", cardLastFour)
		acc.Set("hidden", hidden != 0)
		acc.Set("excludeFromTotal", excludeFromTotal != 0)
		out = append(out, acc)
	}
	return out, rows.Err()
}

func buildSnapshotCategories(ctx context.Context, tx *sql.Tx, userID string) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, kind, level, sort_order, icon, icon_type,
			custom_icon_path, icon_cloud_file_id, icon_cloud_sha256, parent_name, parent_sync_id
		FROM user_category_projection WHERE user_id = ?
		ORDER BY sort_order ASC, name ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("读分类快照：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]any, 0)
	for rows.Next() {
		var (
			syncID, name                                          string
			kind, icon, iconType, customPath, iconFileID, iconSHA sql.NullString
			parentName, parentSyncID                              sql.NullString
			level, sortOrder                                      sql.NullInt64
		)
		if err := rows.Scan(&syncID, &name, &kind, &level, &sortOrder, &icon, &iconType,
			&customPath, &iconFileID, &iconSHA, &parentName, &parentSyncID); err != nil {
			return nil, fmt.Errorf("扫描分类快照：%w", err)
		}
		cat := pyjson.Object{}
		cat.Set("syncId", syncID)
		cat.Set("name", name)
		setNonEmpty := func(key string, v sql.NullString) {
			if v.Valid && v.String != "" {
				cat.Set(key, v.String)
			}
		}
		setNonEmpty("kind", kind)
		if level.Valid {
			cat.Set("level", level.Int64)
		}
		if sortOrder.Valid {
			cat.Set("sortOrder", sortOrder.Int64)
		}
		setNonEmpty("icon", icon)
		setNonEmpty("iconType", iconType)
		setNonEmpty("customIconPath", customPath)
		setNonEmpty("iconCloudFileId", iconFileID)
		setNonEmpty("iconCloudSha256", iconSHA)
		setNonEmpty("parentName", parentName)
		setNonEmpty("parentSyncId", parentSyncID)
		out = append(out, cat)
	}
	return out, rows.Err()
}

func buildSnapshotTags(ctx context.Context, tx *sql.Tx, userID string) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, color FROM user_tag_projection
		WHERE user_id = ? ORDER BY name ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("读标签快照：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]any, 0)
	for rows.Next() {
		var syncID, name string
		var color sql.NullString
		if err := rows.Scan(&syncID, &name, &color); err != nil {
			return nil, fmt.Errorf("扫描标签快照：%w", err)
		}
		tag := pyjson.Object{}
		tag.Set("syncId", syncID)
		tag.Set("name", name)
		if color.Valid && color.String != "" {
			tag.Set("color", color.String)
		}
		out = append(out, tag)
	}
	return out, rows.Err()
}

func buildSnapshotBudgets(ctx context.Context, tx *sql.Tx, ledger *LedgerRef) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, budget_type, category_sync_id, amount, period, start_day, enabled
		FROM read_budget_projection WHERE ledger_id = ?`, ledger.ID)
	if err != nil {
		return nil, fmt.Errorf("读预算快照：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]any, 0)
	for rows.Next() {
		var (
			syncID                    string
			budgetType, catID, period sql.NullString
			amount                    sql.NullFloat64
			startDay                  sql.NullInt64
			enabled                   int64
		)
		if err := rows.Scan(&syncID, &budgetType, &catID, &amount, &period, &startDay, &enabled); err != nil {
			return nil, fmt.Errorf("扫描预算快照：%w", err)
		}
		b := pyjson.Object{}
		b.Set("syncId", syncID)
		b.Set("ledgerSyncId", ledger.ExternalID)
		if budgetType.Valid && budgetType.String != "" {
			b.Set("type", budgetType.String)
		}
		if catID.Valid && catID.String != "" {
			b.Set("categoryId", catID.String)
		}
		if amount.Valid {
			b.Set("amount", amount.Float64)
		}
		if period.Valid && period.String != "" {
			b.Set("period", period.String)
		}
		if startDay.Valid {
			b.Set("startDay", startDay.Int64)
		}
		b.Set("enabled", enabled != 0)
		out = append(out, b)
	}
	return out, rows.Err()
}
