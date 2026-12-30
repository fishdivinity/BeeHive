package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/read"
)

// ---------- 参数读取 helpers ----------

func argString(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func argOptString(args map[string]any, key string) *string {
	if v, ok := args[key].(string); ok {
		return &v
	}
	return nil
}

func argFloat(args map[string]any, key string) (float64, bool) {
	switch v := args[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func argInt(args map[string]any, key string, def int) int {
	if v, ok := argFloat(args, key); ok {
		return int(v)
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}

func argStringList(args map[string]any, key string) []string {
	raw, ok := args[key].([]any)
	if !ok {
		if list, ok2 := args[key].([]string); ok2 {
			return append([]string(nil), list...)
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ---------- 交易投影行 ----------

const txColumns = `sync_id, ledger_id, user_id, tx_type, amount, happened_at, note,
	category_sync_id, category_name, category_kind, account_sync_id, account_name,
	from_account_sync_id, from_account_name, to_account_sync_id, to_account_name,
	tags_csv, tag_sync_ids_json, attachments_json, tx_index, created_by_user_id,
	last_edited_by_user_id, exclude_from_stats, exclude_from_budget, currency_code,
	native_amount, source_change_id`

type txRow struct {
	SyncID             string
	LedgerID           string
	UserID             string
	TxType             string
	Amount             float64
	HappenedAt         time.Time
	Note               *string
	CategorySyncID     *string
	CategoryName       *string
	CategoryKind       *string
	AccountSyncID      *string
	AccountName        *string
	FromAccountSyncID  *string
	FromAccountName    *string
	ToAccountSyncID    *string
	ToAccountName      *string
	TagsCSV            *string
	TagSyncIDsJSON     *string
	AttachmentsJSON    *string
	TxIndex            int
	CreatedByUserID    *string
	LastEditedByUserID *string
	ExcludeFromStats   bool
	ExcludeFromBudget  bool
	CurrencyCode       *string
	NativeAmount       *float64
	SourceChangeID     int64
}

func scanTxRow(scanner interface{ Scan(...any) error }) (txRow, error) {
	var (
		row                                            txRow
		happened                                       string
		note, catID, catName, catKind                  sql.NullString
		accID, accName, fromID, fromName, toID, toName sql.NullString
		tagsCSV, tagIDs, attachments                   sql.NullString
		createdBy, lastEdited, currencyCode            sql.NullString
		nativeAmount                                   sql.NullFloat64
		excludeStats, excludeBudget                    int64
		txIndex                                        int64
	)
	if err := scanner.Scan(&row.SyncID, &row.LedgerID, &row.UserID, &row.TxType, &row.Amount, &happened,
		&note, &catID, &catName, &catKind, &accID, &accName, &fromID, &fromName, &toID, &toName,
		&tagsCSV, &tagIDs, &attachments, &txIndex, &createdBy, &lastEdited,
		&excludeStats, &excludeBudget, &currencyCode, &nativeAmount, &row.SourceChangeID); err != nil {
		return row, err
	}
	row.HappenedAt, _ = parseStoredTime(happened)
	row.Note = nullStr(note)
	row.CategorySyncID = nullStr(catID)
	row.CategoryName = nullStr(catName)
	row.CategoryKind = nullStr(catKind)
	row.AccountSyncID = nullStr(accID)
	row.AccountName = nullStr(accName)
	row.FromAccountSyncID = nullStr(fromID)
	row.FromAccountName = nullStr(fromName)
	row.ToAccountSyncID = nullStr(toID)
	row.ToAccountName = nullStr(toName)
	row.TagsCSV = nullStr(tagsCSV)
	row.TagSyncIDsJSON = nullStr(tagIDs)
	row.AttachmentsJSON = nullStr(attachments)
	row.TxIndex = int(txIndex)
	row.CreatedByUserID = nullStr(createdBy)
	row.LastEditedByUserID = nullStr(lastEdited)
	row.ExcludeFromStats = excludeStats != 0
	row.ExcludeFromBudget = excludeBudget != 0
	row.CurrencyCode = nullStr(currencyCode)
	if nativeAmount.Valid {
		v := nativeAmount.Float64
		row.NativeAmount = &v
	}
	return row, nil
}

func nullStr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func parseTagIDsJSON(raw *string) []any {
	out := []any{}
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return out
	}
	var values []any
	if err := pyjson.DecodeUseNumber([]byte(*raw), &values); err != nil {
		return out
	}
	if values == nil {
		return []any{}
	}
	return values
}

// serializeTx 对齐上游 read_tools._serialize_tx。
func serializeTx(row txRow, categoryName *string) map[string]any {
	var happened any
	if !row.HappenedAt.IsZero() {
		happened = formatISO(row.HappenedAt)
	}
	catName := row.CategoryName
	if categoryName != nil {
		catName = categoryName
	}
	tags := ""
	if row.TagsCSV != nil {
		tags = *row.TagsCSV
	}
	return map[string]any{
		"sync_id":                row.SyncID,
		"revision":               row.SourceChangeID,
		"tx_type":                row.TxType,
		"amount":                 row.Amount,
		"happened_at":            happened,
		"note":                   row.Note,
		"category_name":          catName,
		"category_id":            row.CategorySyncID,
		"account_name":           row.AccountName,
		"account_id":             row.AccountSyncID,
		"from_account_name":      row.FromAccountName,
		"from_account_id":        row.FromAccountSyncID,
		"to_account_name":        row.ToAccountName,
		"to_account_id":          row.ToAccountSyncID,
		"tags":                   tags,
		"tag_ids":                parseTagIDsJSON(row.TagSyncIDsJSON),
		"currency_code":          row.CurrencyCode,
		"native_amount":          row.NativeAmount,
		"exclude_from_stats":     row.ExcludeFromStats,
		"exclude_from_budget":    row.ExcludeFromBudget,
		"created_by_user_id":     row.CreatedByUserID,
		"last_edited_by_user_id": row.LastEditedByUserID,
	}
}

// queryTxRows 执行一条返回 txColumns 的查询。
func queryTxRows(ctx context.Context, q queryer, query string, args ...any) ([]txRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]txRow, 0)
	for rows.Next() {
		row, err := scanTxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// likeEscaped 生成 LIKE 模式（转义 \ % _）。
func likeEscaped(text string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
	return "%" + escaped + "%"
}

// searchConditionSQL 对齐上游 read_tools._search_condition（备注/分类/账户/标签名/标签 ID）。
func (s *Service) searchConditionSQL(ctx context.Context, q queryer, userID, text string) (string, []any, error) {
	pattern := likeEscaped(text)
	cols := []string{"note", "category_name", "account_name", "from_account_name", "to_account_name", "tags_csv"}
	conds := make([]string, 0, len(cols)+4)
	args := make([]any, 0, len(cols)+4)
	for _, col := range cols {
		conds = append(conds, col+` LIKE ? ESCAPE '\'`)
		args = append(args, pattern)
	}
	rows, err := q.QueryContext(ctx, `SELECT sync_id FROM user_tag_projection WHERE user_id = ? AND name LIKE ? ESCAPE '\'`, userID, pattern)
	if err != nil {
		return "", nil, err
	}
	var tagIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return "", nil, err
		}
		tagIDs = append(tagIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", nil, err
	}
	_ = rows.Close()
	for _, id := range tagIDs {
		conds = append(conds, `tag_sync_ids_json LIKE ? ESCAPE '\'`)
		args = append(args, likeEscaped(`"`+id+`"`))
	}
	return "(" + strings.Join(conds, " OR ") + ")", args, nil
}

func (s *Service) readService() *read.Service {
	if s.opts.ReadService != nil {
		return s.opts.ReadService
	}
	return read.New(s.opts.Store)
}

// ---------- 基础读工具（11） ----------

func (s *Service) toolListLedgers(ctx context.Context, call *ToolCall) (any, error) {
	ledgers, err := s.visibleLedgers(ctx, s.db(), call.Auth.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(ledgers))
	for _, led := range ledgers {
		out = append(out, map[string]any{
			"id":              led.ExternalID,
			"name":            led.Name,
			"currency":        led.Currency,
			"month_start_day": led.MonthStartDay,
			"owner_user_id":   led.UserID,
			"shared":          led.UserID != call.Auth.UserID,
			"created_at":      formatISO(led.CreatedAt),
		})
	}
	return out, nil
}

func (s *Service) toolGetActiveLedger(ctx context.Context, call *ToolCall) (any, error) {
	led, err := s.resolveLedger(ctx, s.db(), call.Auth.UserID, "")
	if err != nil {
		return nil, err
	}
	if led == nil {
		return nil, nil
	}
	return map[string]any{"id": led.ExternalID, "name": led.Name, "currency": led.Currency}, nil
}

func (s *Service) toolListTransactions(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	led, err := s.resolveLedger(ctx, s.db(), userID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if led == nil {
		return map[string]any{"items": []any{}, "total": 0}, nil
	}
	filters := map[string]any{
		"ledger": led.ID, "user": userID,
		"date_from": args["date_from"], "date_to": args["date_to"],
		"category": args["category"], "account": args["account"],
		"min_amount": args["min_amount"], "max_amount": args["max_amount"],
		"q": args["q"], "tx_type": args["tx_type"], "category_id": args["category_id"],
		"account_id": args["account_id"], "tag_id": args["tag_id"], "time_zone": args["time_zone"],
	}
	signature := fingerprint(filters)
	currentRev, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	var continuation map[string]any
	if cursor := argString(args, "cursor"); cursor != "" {
		continuation, err = s.decodeCursor(cursor)
		if err != nil {
			return nil, err
		}
	}
	if continuation != nil {
		contRev, _ := jsonInt(continuation["revision"])
		if continuation["filter"] != signature || contRev != currentRev {
			return nil, ValueError("CURSOR_INVALIDATED: filters, permissions or data changed; restart the query")
		}
	}
	where := []string{"ledger_id = ?"}
	params := []any{led.ID}
	if txType := argString(args, "tx_type"); txType != "" {
		if txType != "income" && txType != "expense" && txType != "transfer" {
			return nil, ValueError("Invalid tx_type")
		}
		where = append(where, "tx_type = ?")
		params = append(params, txType)
	}
	if v := argString(args, "category_id"); v != "" {
		where = append(where, "category_sync_id = ?")
		params = append(params, v)
	}
	if v := argString(args, "account_id"); v != "" {
		where = append(where, "(account_sync_id = ? OR from_account_sync_id = ? OR to_account_sync_id = ?)")
		params = append(params, v, v, v)
	}
	if v := argString(args, "tag_id"); v != "" {
		where = append(where, `tag_sync_ids_json LIKE ? ESCAPE '\'`)
		params = append(params, likeEscaped(`"`+v+`"`))
	}
	if v := argString(args, "date_from"); v != "" {
		boundary, err := s.dateBoundary(v, false, argString(args, "time_zone"))
		if err != nil {
			return nil, err
		}
		where = append(where, "happened_at >= ?")
		params = append(params, storeFormatTime(boundary))
	}
	if v := argString(args, "date_to"); v != "" {
		boundary, err := s.dateBoundary(v, true, argString(args, "time_zone"))
		if err != nil {
			return nil, err
		}
		where = append(where, "happened_at < ?")
		params = append(params, storeFormatTime(boundary))
	}
	if v := argString(args, "category"); v != "" {
		where = append(where, "category_name = ?")
		params = append(params, v)
	}
	if v := argString(args, "account"); v != "" {
		where = append(where, "(account_name = ? OR from_account_name = ? OR to_account_name = ?)")
		params = append(params, v, v, v)
	}
	if v, ok := argFloat(args, "min_amount"); ok {
		where = append(where, "ABS(amount) >= ?")
		params = append(params, v)
	}
	if v, ok := argFloat(args, "max_amount"); ok {
		where = append(where, "ABS(amount) <= ?")
		params = append(params, v)
	}
	if qv := strings.TrimSpace(argString(args, "q")); qv != "" {
		cond, cargs, err := s.searchConditionSQL(ctx, s.db(), userID, qv)
		if err != nil {
			return nil, err
		}
		where = append(where, cond)
		params = append(params, cargs...)
	}
	baseWhere := strings.Join(where, " AND ")
	var total int
	if err := s.db().QueryRowContext(ctx, "SELECT COUNT(*) FROM read_tx_projection WHERE "+baseWhere, params...).Scan(&total); err != nil {
		return nil, err
	}
	pageWhere := baseWhere
	pageParams := append([]any{}, params...)
	if continuation != nil {
		stampText, _ := continuation["time"].(string)
		stamp, perr := parseStoredTime(stampText)
		if perr != nil {
			return nil, ValueError("Invalid continuation cursor")
		}
		id, _ := continuation["id"].(string)
		pageWhere += " AND (happened_at < ? OR (happened_at = ? AND sync_id < ?))"
		stored := storeFormatTime(stamp)
		pageParams = append(pageParams, stored, stored, id)
	}
	pageSize := min(max(argInt(args, "limit", 50), 1), 200)
	query := "SELECT " + txColumns + " FROM read_tx_projection WHERE " + pageWhere +
		" ORDER BY happened_at DESC, sync_id DESC LIMIT ?"
	pageParams = append(pageParams, pageSize+1)
	rows, err := queryTxRows(ctx, s.db(), query, pageParams...)
	if err != nil {
		return nil, err
	}
	more := len(rows) > pageSize
	if more {
		rows = rows[:pageSize]
	}
	afterRev, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	if afterRev != currentRev {
		return nil, ValueError("CURSOR_INVALIDATED: data changed during query; restart")
	}
	var nextCursor any
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		cursor, err := s.encodeCursor(map[string]any{
			"filter": signature, "revision": currentRev,
			"time": formatISO(last.HappenedAt), "id": last.SyncID,
		})
		if err != nil {
			return nil, err
		}
		nextCursor = cursor
	}
	items := make([]any, 0, len(rows))
	for _, row := range rows {
		item := serializeTx(row, row.CategoryName)
		item["ledger_id"] = led.ExternalID
		currency := led.Currency
		if row.CurrencyCode != nil && *row.CurrencyCode != "" {
			currency = *row.CurrencyCode
		}
		item["currency_code"] = currency
		items = append(items, item)
	}
	return map[string]any{
		"ledger":      led.Name,
		"ledger_id":   led.ExternalID,
		"currency":    led.Currency,
		"revision":    currentRev,
		"total":       total,
		"has_more":    more,
		"next_cursor": nextCursor,
		"items":       items,
	}, nil
}

func (s *Service) toolGetTransaction(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	syncID := argString(args, "sync_id")
	ledgerFilter := argString(args, "ledger_id")
	ledgers, err := s.visibleLedgers(ctx, s.db(), userID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(ledgers))
	for _, led := range ledgers {
		if ledgerFilter != "" && led.ExternalID != ledgerFilter {
			continue
		}
		ids = append(ids, led.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	query := "SELECT " + txColumns + " FROM read_tx_projection WHERE ledger_id IN (" +
		placeholders(len(ids)) + ") AND sync_id = ? LIMIT 2"
	qargs := make([]any, 0, len(ids)+1)
	for _, id := range ids {
		qargs = append(qargs, id)
	}
	qargs = append(qargs, syncID)
	rows, err := queryTxRows(ctx, s.db(), query, qargs...)
	if err != nil {
		return nil, err
	}
	if len(rows) > 1 {
		return nil, ValueError("Ambiguous sync_id; specify ledger_id")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	out := serializeTx(row, row.CategoryName)
	led, err := s.ledgerByInternalID(ctx, s.db(), row.LedgerID)
	if err != nil {
		return nil, err
	}
	if led != nil {
		out["ledger"] = led.Name
		out["ledger_id"] = led.ExternalID
		currency := led.Currency
		if row.CurrencyCode != nil && *row.CurrencyCode != "" {
			currency = *row.CurrencyCode
		}
		out["currency_code"] = currency
	} else {
		out["ledger"] = nil
		out["ledger_id"] = nil
	}
	attachments := []any{}
	if row.AttachmentsJSON != nil && strings.TrimSpace(*row.AttachmentsJSON) != "" {
		_ = pyjson.DecodeUseNumber([]byte(*row.AttachmentsJSON), &attachments)
		if attachments == nil {
			attachments = []any{}
		}
	}
	out["attachments"] = attachments
	return out, nil
}

func (s *Service) dictionaryOwner(ctx context.Context, q queryer, userID, ledgerID string) (string, error) {
	if ledgerID == "" {
		return userID, nil
	}
	led, err := s.resolveLedger(ctx, q, userID, ledgerID)
	if err != nil {
		return "", err
	}
	if led == nil {
		return "", ValueError("Ledger not found")
	}
	return led.UserID, nil
}

func (s *Service) toolListCategories(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	owner, err := s.dictionaryOwner(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	query := `SELECT sync_id, name, kind, level, parent_name, parent_sync_id, icon, sort_order
		FROM user_category_projection WHERE user_id = ?`
	qargs := []any{owner}
	if kind := argString(args, "kind"); kind != "" {
		query += " AND kind = ?"
		qargs = append(qargs, kind)
	}
	rows, err := s.db().QueryContext(ctx, query, qargs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type cat struct {
		id, name, kind, parentName, parentID, icon string
		level, sortOrder                           int
		hasLevel, hasSort                          bool
	}
	seen := map[string]cat{}
	for rows.Next() {
		var (
			syncID, name, kind, parentName, parentID, icon sql.NullString
			level, sortOrder                               sql.NullInt64
		)
		if err := rows.Scan(&syncID, &name, &kind, &level, &parentName, &parentID, &icon, &sortOrder); err != nil {
			return nil, err
		}
		if _, ok := seen[syncID.String]; ok {
			continue
		}
		seen[syncID.String] = cat{
			id: syncID.String, name: name.String, kind: kind.String,
			parentName: parentName.String, parentID: parentID.String, icon: icon.String,
			level: int(level.Int64), sortOrder: int(sortOrder.Int64),
			hasLevel: level.Valid, hasSort: sortOrder.Valid,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]cat, 0, len(seen))
	for _, c := range seen {
		list = append(list, c)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].kind != list[j].kind {
			return list[i].kind < list[j].kind
		}
		if list[i].sortOrder != list[j].sortOrder {
			return list[i].sortOrder < list[j].sortOrder
		}
		return strings.ToLower(list[i].name) < strings.ToLower(list[j].name)
	})
	out := make([]any, 0, len(list))
	for _, c := range list {
		var level any
		if c.hasLevel {
			level = c.level
		}
		out = append(out, map[string]any{
			"id": c.id, "name": c.name, "kind": c.kind, "level": level,
			"parent_name": c.parentName, "parent_id": c.parentID, "icon": c.icon,
		})
	}
	return out, nil
}

func (s *Service) toolListAccounts(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	owner, err := s.dictionaryOwner(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	query := `SELECT sync_id, name, account_type, currency, initial_balance, hidden, bank_name,
		card_last_four, credit_limit, billing_day, payment_due_day, billing_day_rule, exclude_from_total
		FROM user_account_projection WHERE user_id = ?`
	qargs := []any{owner}
	isOwner := owner == call.Auth.UserID
	if !isOwner {
		query += " AND hidden = 0 AND exclude_from_total = 0"
	}
	if at := argString(args, "account_type"); at != "" {
		query += " AND account_type = ?"
		qargs = append(qargs, at)
	}
	rows, err := s.db().QueryContext(ctx, query, qargs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type acc struct {
		id, name, accountType, currency, bankName, cardLastFour string
		initialBalance, creditLimit                             *float64
		hidden, excludeFromTotal                                bool
		billingDay, paymentDueDay                               *int
		billingDayRule                                          *string
	}
	seen := map[string]acc{}
	for rows.Next() {
		var (
			syncID, name, accountType, currency, bankName, cardLastFour sql.NullString
			initial, credit                                             sql.NullFloat64
			hidden, excludeFromTotal                                    int64
			billing, due                                                sql.NullInt64
			billingDayRule                                              sql.NullString
		)
		if err := rows.Scan(&syncID, &name, &accountType, &currency, &initial, &hidden, &bankName,
			&cardLastFour, &credit, &billing, &due, &billingDayRule, &excludeFromTotal); err != nil {
			return nil, err
		}
		if _, ok := seen[syncID.String]; ok {
			continue
		}
		item := acc{
			id: syncID.String, name: name.String, accountType: accountType.String,
			currency: currency.String, bankName: bankName.String, cardLastFour: cardLastFour.String,
			hidden: hidden != 0, excludeFromTotal: excludeFromTotal != 0,
		}
		if initial.Valid {
			v := initial.Float64
			item.initialBalance = &v
		}
		if credit.Valid {
			v := credit.Float64
			item.creditLimit = &v
		}
		if billing.Valid {
			v := int(billing.Int64)
			item.billingDay = &v
		}
		if due.Valid {
			v := int(due.Int64)
			item.paymentDueDay = &v
		}
		if billingDayRule.Valid {
			v := billingDayRule.String
			item.billingDayRule = &v
		}
		seen[syncID.String] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]acc, 0, len(seen))
	for _, a := range seen {
		list = append(list, a)
	}
	sort.SliceStable(list, func(i, j int) bool { return strings.ToLower(list[i].name) < strings.ToLower(list[j].name) })
	out := make([]any, 0, len(list))
	for _, a := range list {
		initial := 0.0
		if isOwner && a.initialBalance != nil {
			initial = *a.initialBalance
		}
		var currency any
		if a.currency != "" {
			currency = a.currency
		}
		out = append(out, map[string]any{
			"id": a.id, "name": a.name, "account_type": a.accountType, "currency": currency,
			"initial_balance": initial, "hidden": a.hidden, "exclude_from_total": a.excludeFromTotal,
			"bank_name": nullableArg(a.bankName), "card_last_four": nullableArg(a.cardLastFour),
			"credit_limit": a.creditLimit, "billing_day": a.billingDay, "payment_due_day": a.paymentDueDay,
			"billing_day_rule": a.billingDayRule,
		})
	}
	return out, nil
}

func nullableArg(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *Service) toolListTags(ctx context.Context, call *ToolCall) (any, error) {
	owner, err := s.dictionaryOwner(ctx, s.db(), call.Auth.UserID, argString(call.Arguments, "ledger_id"))
	if err != nil {
		return nil, err
	}
	rows, err := s.db().QueryContext(ctx, `SELECT sync_id, name, color FROM user_tag_projection WHERE user_id = ?`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type tag struct{ id, name, color string }
	seen := map[string]tag{}
	for rows.Next() {
		var id, name, color sql.NullString
		if err := rows.Scan(&id, &name, &color); err != nil {
			return nil, err
		}
		if _, ok := seen[id.String]; ok {
			continue
		}
		seen[id.String] = tag{id: id.String, name: name.String, color: color.String}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]tag, 0, len(seen))
	for _, t := range seen {
		list = append(list, t)
	}
	sort.SliceStable(list, func(i, j int) bool { return strings.ToLower(list[i].name) < strings.ToLower(list[j].name) })
	out := make([]any, 0, len(list))
	for _, t := range list {
		out = append(out, map[string]any{"id": t.id, "name": t.name, "color": nullableArg(t.color)})
	}
	return out, nil
}

func (s *Service) toolListBudgets(ctx context.Context, call *ToolCall) (any, error) {
	userID := call.Auth.UserID
	led, err := s.resolveLedger(ctx, s.db(), userID, argString(call.Arguments, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if led == nil {
		return []any{}, nil
	}
	svc := s.readService()
	budgets, err := svc.ListBudgets(ctx, userID, led.ExternalID)
	if err != nil {
		if errors.Is(err, read.ErrLedgerNotFound) {
			return []any{}, nil
		}
		return nil, err
	}
	usage, err := svc.GetBudgetUsage(ctx, userID, led.ExternalID)
	if err != nil {
		return nil, err
	}
	used := map[string]float64{}
	for _, item := range usage.Items {
		used[item.BudgetID] = item.Used
	}
	out := make([]any, 0, len(budgets))
	for _, b := range budgets {
		data := mapFromAny(b)
		identifier, _ := data["id"].(string)
		if identifier == "" {
			identifier, _ = data["sync_id"].(string)
		}
		amount, _ := argFloat(data, "amount")
		spent := used[identifier]
		remaining := amount - spent
		if remaining < 0 {
			remaining = 0
		}
		percent := 0.0
		if amount != 0 {
			percent = math.Round(spent/amount*1000) / 10
		}
		data["id"] = identifier
		data["ledger_id"] = led.ExternalID
		data["currency"] = led.Currency
		data["spent"] = spent
		data["remaining"] = remaining
		data["percent_used"] = percent
		data["exceeded"] = spent > amount
		out = append(out, data)
	}
	return out, nil
}

func (s *Service) toolGetLedgerStats(ctx context.Context, call *ToolCall) (any, error) {
	led, err := s.resolveLedger(ctx, s.db(), call.Auth.UserID, argString(call.Arguments, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if led == nil {
		return nil, nil
	}
	db := s.db()
	var txCount, catCount, accCount, tagCount, budgetCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, led.ID).Scan(&txCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT sync_id) FROM user_category_projection WHERE user_id = ?`, led.UserID).Scan(&catCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT sync_id) FROM user_account_projection WHERE user_id = ?`, led.UserID).Scan(&accCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT sync_id) FROM user_tag_projection WHERE user_id = ?`, led.UserID).Scan(&tagCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_budget_projection WHERE ledger_id = ?`, led.ID).Scan(&budgetCount); err != nil {
		return nil, err
	}
	return map[string]any{
		"ledger": led.Name, "transaction_count": txCount, "category_count": catCount,
		"account_count": accCount, "tag_count": tagCount, "budget_count": budgetCount,
	}, nil
}

func (s *Service) toolGetAnalyticsSummary(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	scope := argString(args, "scope")
	if scope == "" {
		scope = "month"
	}
	if scope != "month" && scope != "year" && scope != "all" {
		return nil, ValueError("scope must be month, year or all")
	}
	tzOffset := argInt(args, "tz_offset_minutes", 0)
	if tzOffset < -720 || tzOffset > 840 {
		return nil, ValueError("Invalid timezone offset")
	}
	led, err := s.resolveLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if led == nil {
		return map[string]any{}, nil
	}
	result, err := s.readService().WorkspaceAnalytics(ctx, call.Auth.UserID, read.AnalyticsFilter{
		Scope: scope, Metric: "expense", Period: argString(args, "period"),
		LedgerID: led.ExternalID, TZOffsetMinutes: tzOffset, NaturalMonth: false,
	})
	if err != nil {
		return nil, err
	}
	top := make([]any, 0, 10)
	for i, row := range result.CategoryRanks {
		if i >= 10 {
			break
		}
		top = append(top, map[string]any{"name": row.CategoryName, "total": row.Total})
	}
	var period any
	if result.Range.Period != nil {
		period = *result.Range.Period
	}
	return map[string]any{
		"ledger":            led.Name,
		"ledger_id":         led.ExternalID,
		"currency":          led.Currency,
		"scope":             scope,
		"period":            period,
		"income":            result.Summary.IncomeTotal,
		"expense":           result.Summary.ExpenseTotal,
		"balance":           result.Summary.Balance,
		"transaction_count": result.Summary.TransactionCount,
		"top_categories":    top,
		"series":            sliceFromAny(result.Series),
		"anomaly_months":    sliceFromAny(result.AnomalyMonths),
		"range":             mapFromAny(result.Range),
		"calculation": map[string]any{
			"currency":           "ledger base; native_amount falls back to amount",
			"exclude_from_stats": true,
			"month_start_day":    led.MonthStartDay,
			"tz_offset_minutes":  tzOffset,
			"refund_policy":      "income and expense stay separate; no inferred refund pairing",
		},
	}, nil
}

func (s *Service) toolSearch(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	qv := argString(args, "q")
	if strings.TrimSpace(qv) == "" {
		return []any{}, nil
	}
	userID := call.Auth.UserID
	ledgers, err := s.visibleLedgers(ctx, s.db(), userID)
	if err != nil {
		return nil, err
	}
	if len(ledgers) == 0 {
		return []any{}, nil
	}
	ids := make([]string, 0, len(ledgers))
	for _, led := range ledgers {
		ids = append(ids, led.ID)
	}
	cond, cargs, err := s.searchConditionSQL(ctx, s.db(), userID, strings.TrimSpace(qv))
	if err != nil {
		return nil, err
	}
	limit := min(max(argInt(args, "limit", 20), 1), 100)
	qargs := make([]any, 0, len(ids)+len(cargs)+1)
	for _, id := range ids {
		qargs = append(qargs, id)
	}
	qargs = append(qargs, cargs...)
	qargs = append(qargs, limit)
	rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE ledger_id IN ("+
		placeholders(len(ids))+") AND "+cond+" ORDER BY happened_at DESC, sync_id DESC LIMIT ?", qargs...)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, serializeTx(row, row.CategoryName))
	}
	return out, nil
}

// storeFormatTime 与投影 happened_at 列的落盘形态一致（UTC 文本）。
func storeFormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}
