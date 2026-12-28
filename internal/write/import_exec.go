package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/store"
)

// ImportLedgerInfo 是导入目标账本的最小视图（对齐上游 _resolve_target_ledger 返回的 Ledger）。
type ImportLedgerInfo struct {
	InternalID  string
	OwnerUserID string
	ExternalID  string
	Currency    string
}

// ImportInput 是单事务导入执行的业务入参（已经过 ApplyMapping 的交易集合和策略）。
type ImportInput struct {
	Transactions  []importdata.ImportTransaction
	AutoTagNames  []string
	DedupStrategy string
}

// ImportProgress 在事务内逐阶段回调；返回错误会中止并回滚（例如 SSE 写失败/客户端断开）。
type ImportProgress func(stage string, done, total, skipped int) error

// ImportResult 是 ExecuteImport 的提交结果（审计与 SSE complete/WS 广播用）。
type ImportResult struct {
	LedgerExternalID   string
	LedgerOwnerUserID  string
	NewChangeID        int64
	CreatedTxCount     int
	SkippedCount       int
	NewAccounts        []string
	NewCategoriesCount int
	NewTagsCount       int
}

// ImportRunError 携带上游 SSE error 帧字段；其余未知错误由路由层折叠成 WRITE_UNKNOWN。
type ImportRunError struct {
	Code      string
	RowNumber int
	FieldName *string
	Message   string
	RawLine   string
}

func (e *ImportRunError) Error() string { return e.Message }

//go:fix inline
func importFieldPtr(v string) *string { return new(v) }

// pyReprString 对齐 Python repr(str) 的常见形态（用于错误消息里的名字）。
func pyReprString(s string) string {
	if !strings.ContainsAny(s, "'\"\\") {
		return "'" + s + "'"
	}
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = "\""
	}
	var b strings.Builder
	b.WriteString(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote[0]):
			b.WriteString(`\` + quote)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(quote)
	return b.String()
}

func ledgerCurrencyValue(ledger *ledgerRef) string {
	if ledger != nil && strings.TrimSpace(ledger.Currency) != "" {
		return ledger.Currency
	}
	return "CNY"
}

// importOwnerSnapshot 是一次导入开始时按 owner 加载的可变用户级投影行。
// 上游在 execute 开头 build 一次 snapshot，create_account/create_category/create_tag
// 会原地 append 新实体；共享账本 editor 的事件/投影写在导入者名下，重查 owner 投影
// 看不到本次新建行，所以重名校验与父分类解析必须用这份内存快照。
type importOwnerSnapshot struct {
	accounts   []map[string]any
	categories []map[string]any
	tags       []map[string]any
}

// loadImportSnapshotTx 从当前账本投影构建 owner 快照行与导入现有集合
// （与 sync.buildSnapshot + importdata.BuildExistingSets 保持一致：账户/分类/标签按
// 账本 owner，交易按 ledger_id）。
func loadImportSnapshotTx(ctx context.Context, tx *sql.Tx, ledger *ledgerRef) (*importOwnerSnapshot, *importdata.ExistingSets, error) {
	accounts, err := loadSpecRows(ctx, tx, accountProjectionSpec(), ledger.UserID)
	if err != nil {
		return nil, nil, err
	}
	categories, err := loadSpecRows(ctx, tx, categoryProjectionSpec(), ledger.UserID)
	if err != nil {
		return nil, nil, err
	}
	tags, err := loadSpecRows(ctx, tx, tagProjectionSpec(), ledger.UserID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT tx_type, amount, happened_at FROM read_tx_projection WHERE ledger_id = ?`, ledger.ID)
	if err != nil {
		return nil, nil, &UnexpectedError{Err: fmt.Errorf("读交易投影：%w", err)}
	}
	items := make([]any, 0)
	for rows.Next() {
		var (
			txType     sql.NullString
			amount     sql.NullFloat64
			happenedAt sql.NullString
		)
		if err := rows.Scan(&txType, &amount, &happenedAt); err != nil {
			rows.Close()
			return nil, nil, &UnexpectedError{Err: fmt.Errorf("扫描交易投影：%w", err)}
		}
		item := map[string]any{
			"type":   txType.String,
			"amount": amount.Float64,
		}
		if t, ok := parseTimeValue(happenedAt.String); ok {
			item["happenedAt"] = formatISO(t)
		} else {
			item["happenedAt"] = happenedAt.String
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, &UnexpectedError{Err: err}
	}
	rows.Close()
	snapshot := map[string]any{
		"accounts":   asAnyMapSlice(accounts),
		"categories": asAnyMapSlice(categories),
		"tags":       asAnyMapSlice(tags),
		"items":      items,
	}
	ownerRows := &importOwnerSnapshot{accounts: accounts, categories: categories, tags: tags}
	return ownerRows, importdata.BuildExistingSets(snapshot), nil
}

// existingSetsTx 从当前账本投影构建导入现有集合（upload/preview 统计用）。
func existingSetsTx(ctx context.Context, tx *sql.Tx, ledger *ledgerRef) (*importdata.ExistingSets, error) {
	_, sets, err := loadImportSnapshotTx(ctx, tx, ledger)
	return sets, err
}

func asAnyMapSlice(rows []map[string]any) []any {
	out := make([]any, len(rows))
	for i, row := range rows {
		out[i] = row
	}
	return out
}

// ResolveImportLedger 解析导入目标账本：仅 owner/editor。
// viewer 与不存在/非成员同样返回 ErrLedgerNotFound，避免泄露账本存在性。
func (e *Engine) ResolveImportLedger(ctx context.Context, userID, ledgerExternalID string) (*ImportLedgerInfo, error) {
	var out *ImportLedgerInfo
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := loadLedgerTx(ctx, tx, userID, ledgerExternalID, store.LedgerWriteRoles())
		if err != nil {
			return err
		}
		out = &ImportLedgerInfo{
			InternalID:  ledger.ID,
			OwnerUserID: ledger.UserID,
			ExternalID:  ledger.ExternalID,
			Currency:    ledgerCurrencyValue(ledger),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ImportExistingSets 解析目标账本并返回导入统计所需的现有集合（upload/preview 用）。
func (e *Engine) ImportExistingSets(ctx context.Context, userID, ledgerExternalID string) (*ImportLedgerInfo, *importdata.ExistingSets, error) {
	var (
		info *ImportLedgerInfo
		sets *importdata.ExistingSets
	)
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := loadLedgerTx(ctx, tx, userID, ledgerExternalID, store.LedgerWriteRoles())
		if err != nil {
			return err
		}
		info = &ImportLedgerInfo{
			InternalID:  ledger.ID,
			OwnerUserID: ledger.UserID,
			ExternalID:  ledger.ExternalID,
			Currency:    ledgerCurrencyValue(ledger),
		}
		existing, err := existingSetsTx(ctx, tx, ledger)
		if err != nil {
			return err
		}
		sets = existing
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return info, sets, nil
}

type importResultHolder struct {
	res *ImportResult
}

func (h *importResultHolder) setReplayed(bool) {}

// ExecuteImport 在单个事务内完成导入写侧：新账户 → 新分类（父先子后）→ 新标签 →
// 交易 → 审计；任一步失败整体回滚。复用 Engine 的写锁、账本解析与投影/事件写入。
func (e *Engine) ExecuteImport(ctx context.Context, sc Scope, in ImportInput, progress ImportProgress) (*ImportResult, error) {
	sc.DeviceID = strings.TrimSpace(sc.DeviceID)
	if sc.DeviceID == "" {
		sc.DeviceID = "web-import"
	}
	// 导入不是幂等头写；清掉可能残留的幂等键避免误走回执路径。
	sc.IdempotencyKey = ""
	sc.FingerprintPayload = nil
	// 共享账本导入仅 owner/editor；个人账本 owner 角色同为 owner。
	sc.RequiredRoles = store.LedgerWriteRoles()
	res, err := e.execute(ctx, execRequest{
		scope:            sc,
		ledgerExternalID: sc.LedgerExternalID,
		strictBase:       false,
		newResult:        func() replayable { return &importResultHolder{} },
		run: func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error) {
			result, err := e.executeImportTx(ctx, tx, sc, ledger, in, progress, now)
			if err != nil {
				return nil, err
			}
			return &importResultHolder{res: result}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*importResultHolder).res, nil
}

func (e *Engine) executeImportTx(
	ctx context.Context,
	tx *sql.Tx,
	sc Scope,
	ledger *ledgerRef,
	in ImportInput,
	progress ImportProgress,
	now time.Time,
) (*ImportResult, error) {
	ownerRows, existing, err := loadImportSnapshotTx(ctx, tx, ledger)
	if err != nil {
		return nil, err
	}
	var (
		lastSeq    int64
		emittedAny bool
	)

	// 1) 新账户（按交易出现顺序去重）。
	newAccounts := importdata.CollectNewAccounts(in.Transactions, existing.AccountNames)
	accountCurrency := ledgerCurrencyValue(ledger)
	for i, name := range newAccounts {
		if e := validateAccountNameUnique(ownerRows.accounts, name, ""); e != nil {
			return nil, mapImportErr("WRITE_ACCOUNT_FAILED", 0, "account_name", fmt.Sprintf("create account %s failed: %v", pyReprString(name), e), "")
		}
		payload := map[string]any{"name": name, "currency": accountCurrency}
		accountID := newSyncID("acc")
		item := map[string]any{"syncId": accountID}
		if err := buildAccountFields(item, payload, true); err != nil {
			return nil, mapImportErr("WRITE_ACCOUNT_FAILED", 0, "account_name", fmt.Sprintf("create account %s failed: %v", pyReprString(name), err), "")
		}
		markActor(item, sc.UserID, true)
		seq, err := emitUserEntityUpsert(ctx, tx, sc.UserID, "account", accountID, item, sc.DeviceID, now)
		if err != nil {
			return nil, mapImportErr("WRITE_ACCOUNT_FAILED", 0, "account_name", fmt.Sprintf("create account %s failed: %v", pyReprString(name), err), "")
		}
		ownerRows.accounts = append(ownerRows.accounts, item)
		lastSeq, emittedAny = seq, true
		if progress != nil {
			if err := progress("accounts", i+1, len(newAccounts), 0); err != nil {
				return nil, err
			}
		}
	}

	// 2) 新分类（父先子后；跳过 transfer）。
	newCategories := importdata.CollectNewCategories(in.Transactions, existing.CategoryKeys)
	for i, cat := range newCategories {
		if e := validateCategoryNameKindUnique(ownerRows.categories, cat.Name, cat.Kind, ""); e != nil {
			return nil, mapImportErr("WRITE_CATEGORY_FAILED", 0, "category_name", fmt.Sprintf("create category %s/%s failed: %v", pyReprString(cat.Name), pyReprString(cat.Kind), e), "")
		}
		level := int64(1)
		if cat.ParentName != nil {
			level = 2
		}
		payload := map[string]any{
			"name":        cat.Name,
			"kind":        cat.Kind,
			"level":       level,
			"parent_name": nil,
		}
		if cat.ParentName != nil {
			payload["parent_name"] = *cat.ParentName
		}
		categoryID := newSyncID("cat")
		item := map[string]any{
			"syncId":          categoryID,
			"name":            cat.Name,
			"kind":            cat.Kind,
			"level":           optionalSnapInt(payload["level"]),
			"sortOrder":       nil,
			"icon":            nil,
			"iconType":        nil,
			"customIconPath":  nil,
			"iconCloudFileId": nil,
			"iconCloudSha256": nil,
			"parentSyncId":    nil,
			"parentName":      nil,
		}
		if err := setCategoryParent(ownerRows.categories, item, payload, true); err != nil {
			return nil, mapImportErr("WRITE_CATEGORY_FAILED", 0, "category_name", fmt.Sprintf("create category %s/%s failed: %v", pyReprString(cat.Name), pyReprString(cat.Kind), err), "")
		}
		// 导入创建的分类同样遵守 Material 默认图标契约；custom/community 不覆盖。
		item = EnsureMaterialCategoryIcon(item)
		markActor(item, sc.UserID, true)
		seq, err := emitUserEntityUpsert(ctx, tx, sc.UserID, "category", categoryID, item, sc.DeviceID, now)
		if err != nil {
			return nil, mapImportErr("WRITE_CATEGORY_FAILED", 0, "category_name", fmt.Sprintf("create category %s/%s failed: %v", pyReprString(cat.Name), pyReprString(cat.Kind), err), "")
		}
		ownerRows.categories = append(ownerRows.categories, item)
		lastSeq, emittedAny = seq, true
		if progress != nil {
			if err := progress("categories", i+1, len(newCategories), 0); err != nil {
				return nil, err
			}
		}
	}

	// 3) 新标签（auto_tags 先，再逐笔交易标签）。
	newTags := importdata.CollectNewTags(in.Transactions, in.AutoTagNames, existing.TagNames)
	for i, name := range newTags {
		tagID, seq, err := createTagInTxValidated(ctx, tx, sc.UserID, sc.DeviceID, map[string]any{"name": name}, now, ownerRows.tags)
		if err != nil {
			return nil, mapImportErr("WRITE_TAG_FAILED", 0, "tag", fmt.Sprintf("create tag %s failed: %v", pyReprString(name), err), "")
		}
		ownerRows.tags = append(ownerRows.tags, map[string]any{"syncId": tagID, "name": name})
		lastSeq, emittedAny = seq, true
		if progress != nil {
			if err := progress("tags", i+1, len(newTags), 0); err != nil {
				return nil, err
			}
		}
	}

	// 4) 交易：skip_duplicates 去重（已有集合 + 本次已插入集合）。
	skipped := 0
	total := len(in.Transactions)
	lastProgressEmit := 0
	seenKeys := make(map[importdata.DedupKey]struct{}, len(existing.DedupKeys))
	for k := range existing.DedupKeys {
		seenKeys[k] = struct{}{}
	}
	for idx, txRow := range in.Transactions {
		position := idx + 1
		dedupKey := importdata.DedupKeyFor(txRow)
		skipRow := false
		if in.DedupStrategy == "skip_duplicates" {
			if _, ok := seenKeys[dedupKey]; ok {
				skipped++
				skipRow = true
			}
		}
		if !skipRow {
			seenKeys[dedupKey] = struct{}{}
			payload := map[string]any{
				"tx_type":           txRow.TxType,
				"amount":            txRow.Amount.Float64(),
				"happened_at":       importdata.FormatISO(txRow.HappenedAt),
				"note":              optionalStringValue(txRow.Note),
				"currency_code":     optionalStringValue(txRow.CurrencyCode),
				"category_name":     optionalStringValue(txRow.CategoryName),
				"account_name":      optionalStringValue(txRow.AccountName),
				"from_account_name": optionalStringValue(txRow.FromAccountName),
				"to_account_name":   optionalStringValue(txRow.ToAccountName),
			}
			if txRow.TxType != "transfer" {
				payload["category_kind"] = txRow.TxType
			} else {
				payload["category_kind"] = nil
			}
			if merged := importdata.MergedTags(txRow.TagNames, in.AutoTagNames); len(merged) > 0 {
				payload["tags"] = merged
			}
			txID, item, err := buildTxCreateItem(payload, sc.UserID, now)
			if err != nil {
				return nil, mapImportErr("WRITE_TX_FAILED", txRow.SourceRowNumber, "", fmt.Sprintf("create transaction failed: %v", err), txRow.SourceRawLine)
			}
			wire := fullTransactionChange(item)
			seq, err := emitTxUpsert(ctx, tx, ledger, txID, item, wire, sc.DeviceID, sc.UserID, now)
			if err != nil {
				return nil, mapImportErr("WRITE_TX_FAILED", txRow.SourceRowNumber, "", fmt.Sprintf("create transaction failed: %v", err), txRow.SourceRawLine)
			}
			lastSeq, emittedAny = seq, true
		}
		if position-lastProgressEmit >= 100 || position == total {
			lastProgressEmit = position
			if progress != nil {
				if err := progress("transactions", position, total, skipped); err != nil {
					return nil, err
				}
			}
		}
	}

	// 5) 变更号 + 审计（同事务）。
	newChangeID := lastSeq
	if !emittedAny {
		latest, err := latestLedgerChangeID(ctx, tx, ledger.ID)
		if err != nil {
			return nil, err
		}
		newChangeID = latest
	}
	auditUserID := sc.UserID
	auditLedgerID := ledger.ID
	autoTags := in.AutoTagNames
	if autoTags == nil {
		autoTags = []string{}
	}
	metadata := map[string]any{
		"ledgerId":           ledger.ExternalID,
		"newChangeId":        newChangeID,
		"createdTxCount":     total - skipped,
		"skippedCount":       skipped,
		"newAccounts":        newAccounts,
		"newCategoriesCount": len(newCategories),
		"newTagsCount":       len(newTags),
		"dedupStrategy":      in.DedupStrategy,
		"autoTagNames":       autoTags,
	}
	if err := store.InsertAuditLogTx(ctx, tx, &auditUserID, &auditLedgerID, "web_import_csv", metadata, now); err != nil {
		return nil, &UnexpectedError{Err: err}
	}
	return &ImportResult{
		LedgerExternalID:   ledger.ExternalID,
		LedgerOwnerUserID:  ledger.UserID,
		NewChangeID:        newChangeID,
		CreatedTxCount:     total - skipped,
		SkippedCount:       skipped,
		NewAccounts:        newAccounts,
		NewCategoriesCount: len(newCategories),
		NewTagsCount:       len(newTags),
	}, nil
}

func optionalStringValue(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func mapImportErr(code string, row int, field, message, rawLine string) *ImportRunError {
	var fieldPtr *string
	if field != "" {
		fieldPtr = new(field)
	}
	return &ImportRunError{
		Code:      code,
		RowNumber: row,
		FieldName: fieldPtr,
		Message:   message,
		RawLine:   rawLine,
	}
}

// ImportErrorCode 返回执行错误是否是可识别的 ImportRunError。
func AsImportRunError(err error) (*ImportRunError, bool) {
	if runErr, ok := errors.AsType[*ImportRunError](err); ok {
		return runErr, true
	}
	return nil, false
}
