package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxAnalysisGroups = 10000

// tagArraySQL mirrors the decoded tag-id view: only a JSON array contributes
// tag IDs, and malformed or non-array values are treated as empty.
const tagArraySQL = `(CASE WHEN json_valid(tag_sync_ids_json)
	THEN CASE WHEN json_type(tag_sync_ids_json) = 'array' THEN tag_sync_ids_json ELSE '[]' END
	ELSE '[]' END)`

func tagMembershipSQL(tagID string) (string, []any) {
	return `EXISTS (SELECT 1 FROM json_each(` + tagArraySQL + `) je WHERE je.value = ?)`, []any{tagID}
}

func tagsPresentSQL(tagIDs []string) (string, []any) {
	args := make([]any, 0, len(tagIDs)+1)
	for _, id := range tagIDs {
		args = append(args, id)
	}
	args = append(args, len(tagIDs))
	return `(SELECT COUNT(DISTINCT je.value) FROM json_each(` + tagArraySQL + `) je
		WHERE je.value IN (` + placeholders(len(tagIDs)) + `)) = ?`, args
}

func nullableFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func strconvParseFloat(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}

type txFilter struct {
	DateFrom        *string
	DateTo          *string
	TxType          *string
	CategoryIDs     []string
	AccountIDs      []string
	TagIDs          []string
	MemberUserIDs   []string
	NoteContains    *string
	MinAmount       *float64
	MaxAmount       *float64
	IncludeExcluded bool
}

func parseTxFilter(raw any) txFilter {
	out := txFilter{CategoryIDs: []string{}, AccountIDs: []string{}, TagIDs: []string{}, MemberUserIDs: []string{}}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	out.DateFrom = argOptString(m, "date_from")
	out.DateTo = argOptString(m, "date_to")
	out.TxType = argOptString(m, "tx_type")
	out.CategoryIDs = append(out.CategoryIDs, argStringList(m, "category_ids")...)
	out.AccountIDs = append(out.AccountIDs, argStringList(m, "account_ids")...)
	out.TagIDs = append(out.TagIDs, argStringList(m, "tag_ids")...)
	out.MemberUserIDs = append(out.MemberUserIDs, argStringList(m, "member_user_ids")...)
	out.NoteContains = argOptString(m, "note_contains")
	if v, ok := argFloat(m, "min_amount"); ok {
		out.MinAmount = &v
	}
	if v, ok := argFloat(m, "max_amount"); ok {
		out.MaxAmount = &v
	}
	out.IncludeExcluded = argBool(m, "include_excluded", false)
	return out
}

// txFilterDump 对齐上游 Pydantic model_dump(mode="json") 的键集合。
func txFilterDump(f txFilter) map[string]any {
	list := func(in []string) []any {
		out := make([]any, 0, len(in))
		for _, v := range in {
			out = append(out, v)
		}
		return out
	}
	var dateFrom, dateTo, txType, note any
	if f.DateFrom != nil {
		dateFrom = *f.DateFrom
	}
	if f.DateTo != nil {
		dateTo = *f.DateTo
	}
	if f.TxType != nil {
		txType = *f.TxType
	}
	if f.NoteContains != nil {
		note = *f.NoteContains
	}
	var minA, maxA any
	if f.MinAmount != nil {
		minA = *f.MinAmount
	}
	if f.MaxAmount != nil {
		maxA = *f.MaxAmount
	}
	return map[string]any{
		"date_from": dateFrom, "date_to": dateTo, "tx_type": txType,
		"category_ids": list(f.CategoryIDs), "account_ids": list(f.AccountIDs),
		"tag_ids": list(f.TagIDs), "member_user_ids": list(f.MemberUserIDs),
		"note_contains": note, "min_amount": minA, "max_amount": maxA,
		"include_excluded": f.IncludeExcluded,
	}
}

func formatLocalISO(t time.Time, loc *time.Location) string {
	local := t.In(loc)
	_, offset := local.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	base := local.Format("2006-01-02T15:04:05")
	if micro := local.Nanosecond() / 1000; micro != 0 {
		base += fmt.Sprintf(".%06d", micro)
	}
	return fmt.Sprintf("%s%s%02d:%02d", base, sign, offset/3600, (offset%3600)/60)
}

func (s *Service) toolAnalyzeTransactions(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	ledgerArg := argString(args, "ledger_id")
	filters := parseTxFilter(args["filters"])
	if filters.MinAmount != nil && filters.MaxAmount != nil && *filters.MinAmount > *filters.MaxAmount {
		return nil, ValueError("Invalid amount range")
	}
	groupBy := argString(args, "group_by")
	if groupBy == "" {
		groupBy = "month"
	}
	switch groupBy {
	case "none", "day", "week", "month", "category", "account", "tag", "member", "type":
	default:
		return nil, ValueError("Invalid group_by")
	}
	timeZoneArg := argString(args, "time_zone")
	loc, zoneName, err := s.zone(timeZoneArg)
	if err != nil {
		return nil, err
	}
	topN := min(max(argInt(args, "top_n", 100), 1), 500)
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerArg, false, false)
	if err != nil {
		return nil, err
	}
	baseline, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	accountCurrencies := map[string]string{}
	accRows, err := s.db().QueryContext(ctx, `SELECT sync_id, COALESCE(currency,'') FROM user_account_projection WHERE user_id = ?`, led.UserID)
	if err != nil {
		return nil, err
	}
	for accRows.Next() {
		var syncID, currency string
		if err := accRows.Scan(&syncID, &currency); err != nil {
			_ = accRows.Close()
			return nil, err
		}
		accountCurrencies[syncID] = currency
	}
	_ = accRows.Close()
	collect := func(criteria txFilter) (map[string]any, error) {
		where := []string{"ledger_id = ?"}
		params := []any{led.ID}
		if criteria.DateFrom != nil && *criteria.DateFrom != "" {
			boundary, err := s.dateBoundary(*criteria.DateFrom, false, zoneName)
			if err != nil {
				return nil, err
			}
			where = append(where, "happened_at >= ?")
			params = append(params, storeFormatTime(boundary))
		}
		if criteria.DateTo != nil && *criteria.DateTo != "" {
			boundary, err := s.dateBoundary(*criteria.DateTo, true, zoneName)
			if err != nil {
				return nil, err
			}
			where = append(where, "happened_at < ?")
			params = append(params, storeFormatTime(boundary))
		}
		if criteria.TxType != nil && *criteria.TxType != "" {
			where = append(where, "tx_type = ?")
			params = append(params, *criteria.TxType)
		}
		if len(criteria.CategoryIDs) > 0 {
			where = append(where, "category_sync_id IN ("+placeholders(len(criteria.CategoryIDs))+")")
			for _, id := range criteria.CategoryIDs {
				params = append(params, id)
			}
		}
		if len(criteria.AccountIDs) > 0 {
			ph := placeholders(len(criteria.AccountIDs))
			where = append(where, "(account_sync_id IN ("+ph+") OR from_account_sync_id IN ("+ph+") OR to_account_sync_id IN ("+ph+"))")
			for range 3 {
				for _, id := range criteria.AccountIDs {
					params = append(params, id)
				}
			}
		}
		if len(criteria.MemberUserIDs) > 0 {
			where = append(where, "created_by_user_id IN ("+placeholders(len(criteria.MemberUserIDs))+")")
			for _, id := range criteria.MemberUserIDs {
				params = append(params, id)
			}
		}
		if criteria.NoteContains != nil && *criteria.NoteContains != "" {
			where = append(where, `note LIKE ? ESCAPE '\'`)
			params = append(params, likeEscaped(*criteria.NoteContains))
		}
		if criteria.MinAmount != nil {
			where = append(where, "amount >= ?")
			params = append(params, *criteria.MinAmount)
		}
		if criteria.MaxAmount != nil {
			where = append(where, "amount <= ?")
			params = append(params, *criteria.MaxAmount)
		}
		if !criteria.IncludeExcluded {
			where = append(where, "exclude_from_stats = 0")
		}
		if len(criteria.TagIDs) > 0 {
			cond, targs := tagsPresentSQL(criteria.TagIDs)
			where = append(where, cond)
			params = append(params, targs...)
		}
		rows, err := s.db().QueryContext(ctx, `SELECT sync_id, tx_type, amount, native_amount, currency_code,
			from_account_sync_id, happened_at, category_sync_id, category_name, account_sync_id,
			tag_sync_ids_json, created_by_user_id
			FROM read_tx_projection WHERE `+strings.Join(where, " AND ")+` ORDER BY happened_at ASC, sync_id ASC`, params...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		totals := map[string]any{
			"income": 0.0, "expense": 0.0, "transfer": 0.0,
			"transaction_count": 0, "transfer_by_currency": map[string]any{},
		}
		totalIncome, totalExpense, totalTransfer := 0.0, 0.0, 0.0
		totalTransferByCurrency := map[string]float64{}
		groups := map[string]map[string]any{}
		var first, last any
		type analysisRow struct {
			SyncID, TxType                string
			Amount                        float64
			NativeAmount                  *float64
			CurrencyCode                  *string
			FromAccountSyncID             *string
			HappenedAt                    time.Time
			CategorySyncID, CategoryName  *string
			AccountSyncID, TagSyncIDsJSON *string
			CreatedByUserID               *string
		}
		for rows.Next() {
			var (
				row                                             analysisRow
				native                                          sql.NullFloat64
				currency, fromAccount, categoryID, categoryName sql.NullString
				accountID, tagIDs, createdBy                    sql.NullString
				happened                                        string
			)
			if err := rows.Scan(&row.SyncID, &row.TxType, &row.Amount, &native, &currency, &fromAccount,
				&happened, &categoryID, &categoryName, &accountID, &tagIDs, &createdBy); err != nil {
				return nil, err
			}
			row.NativeAmount = nullableFloatPtr(native)
			row.CurrencyCode = nullStr(currency)
			row.FromAccountSyncID = nullStr(fromAccount)
			row.HappenedAt, _ = parseStoredTime(happened)
			row.CategorySyncID = nullStr(categoryID)
			row.CategoryName = nullStr(categoryName)
			row.AccountSyncID = nullStr(accountID)
			row.TagSyncIDsJSON = nullStr(tagIDs)
			row.CreatedByUserID = nullStr(createdBy)
			totals["transaction_count"] = totals["transaction_count"].(int) + 1
			amount := row.Amount
			if row.NativeAmount != nil {
				amount = *row.NativeAmount
			}
			transferCurrency := ""
			if row.CurrencyCode != nil && *row.CurrencyCode != "" {
				transferCurrency = *row.CurrencyCode
			} else if row.FromAccountSyncID != nil && accountCurrencies[*row.FromAccountSyncID] != "" {
				transferCurrency = accountCurrencies[*row.FromAccountSyncID]
			} else {
				transferCurrency = led.Currency
			}
			if row.TxType == "transfer" {
				totalTransferByCurrency[transferCurrency] += row.Amount
				if transferCurrency != led.Currency && row.NativeAmount == nil {
					amount = 0
				}
			}
			switch row.TxType {
			case "income":
				totalIncome += amount
			case "expense":
				totalExpense += amount
			case "transfer":
				totalTransfer += amount
			}
			local := row.HappenedAt.In(loc)
			iso := formatLocalISO(row.HappenedAt, loc)
			if first == nil {
				first = iso
			}
			last = iso
			var keys []string
			switch groupBy {
			case "day":
				keys = []string{local.Format("2006-01-02")}
			case "week":
				y, w := local.ISOWeek()
				keys = []string{fmt.Sprintf("%04d-W%02d", y, w)}
			case "month":
				keys = []string{local.Format("2006-01")}
			case "category":
				key := "(uncategorized)"
				if row.CategorySyncID != nil && *row.CategorySyncID != "" {
					key = *row.CategorySyncID
				}
				keys = []string{key}
			case "account":
				key := "(unassigned)"
				if row.AccountSyncID != nil && *row.AccountSyncID != "" {
					key = *row.AccountSyncID
				} else if row.FromAccountSyncID != nil && *row.FromAccountSyncID != "" {
					key = *row.FromAccountSyncID
				}
				keys = []string{key}
			case "tag":
				tags := parseTagIDsJSON(row.TagSyncIDsJSON)
				if len(tags) == 0 {
					keys = []string{"(untagged)"}
				} else {
					for _, raw := range tags {
						if id, ok := raw.(string); ok {
							keys = append(keys, id)
						}
					}
				}
			case "member":
				key := led.UserID
				if row.CreatedByUserID != nil && *row.CreatedByUserID != "" {
					key = *row.CreatedByUserID
				}
				keys = []string{key}
			case "type":
				keys = []string{row.TxType}
			default:
				keys = []string{"all"}
			}
			for _, key := range keys {
				slot, ok := groups[key]
				if !ok {
					if len(groups) >= maxAnalysisGroups {
						return nil, ValueError("Analysis produced more than %d groups; narrow the date range or choose a coarser group_by", maxAnalysisGroups)
					}
					slot = map[string]any{
						"key": key, "income": 0.0, "expense": 0.0, "transfer": 0.0,
						"transfer_by_currency": map[string]any{}, "transaction_count": 0,
						"sample_sync_ids": []any{}, "category_name": nil,
					}
					if groupBy == "category" && row.CategoryName != nil {
						slot["category_name"] = *row.CategoryName
					}
					groups[key] = slot
				}
				slot["transaction_count"] = slot["transaction_count"].(int) + 1
				tbc := slot["transfer_by_currency"].(map[string]any)
				if row.TxType == "transfer" {
					existing, _ := tbc[transferCurrency].(float64)
					tbc[transferCurrency] = existing + row.Amount
				}
				switch row.TxType {
				case "income":
					slot["income"] = slot["income"].(float64) + amount
				case "expense":
					slot["expense"] = slot["expense"].(float64) + amount
				case "transfer":
					slot["transfer"] = slot["transfer"].(float64) + amount
				}
				samples := slot["sample_sync_ids"].([]any)
				if len(samples) < 10 {
					slot["sample_sync_ids"] = append(samples, row.SyncID)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		totals["income"] = totalIncome
		totals["expense"] = totalExpense
		totals["transfer"] = totalTransfer
		tbcOut := map[string]any{}
		for k, v := range totalTransferByCurrency {
			tbcOut[k] = v
		}
		totals["transfer_by_currency"] = tbcOut
		totals["balance"] = totalIncome - totalExpense
		values := make([]map[string]any, 0, len(groups))
		for _, slot := range groups {
			values = append(values, slot)
		}
		if groupBy == "day" || groupBy == "week" || groupBy == "month" {
			sort.SliceStable(values, func(i, j int) bool {
				return values[i]["key"].(string) < values[j]["key"].(string)
			})
		} else {
			sort.SliceStable(values, func(i, j int) bool {
				ei, ej := values[i]["expense"].(float64), values[j]["expense"].(float64)
				if ei != ej {
					return ei > ej
				}
				return values[i]["key"].(string) < values[j]["key"].(string)
			})
		}
		limit := topN
		truncated := len(values) > limit
		if len(values) > limit {
			values = values[:limit]
		}
		groupItems := make([]any, 0, len(values))
		for _, v := range values {
			groupItems = append(groupItems, v)
		}
		var firstOut, lastOut any
		firstOut, lastOut = first, last
		return map[string]any{
			"totals":           totals,
			"groups":           groupItems,
			"total_groups":     len(groups),
			"groups_truncated": truncated,
			"recorded_coverage": map[string]any{
				"first_transaction": firstOut, "last_transaction": lastOut,
				"completeness": "Only recorded data; source/checkpoint coverage is separate",
			},
		}, nil
	}
	result, err := collect(filters)
	if err != nil {
		return nil, err
	}
	if rawComp, ok := args["comparison"]; ok && rawComp != nil {
		comparison := parseTxFilter(rawComp)
		if comparison.MinAmount != nil && comparison.MaxAmount != nil && *comparison.MinAmount > *comparison.MaxAmount {
			return nil, ValueError("Invalid amount range")
		}
		other, err := collect(comparison)
		if err != nil {
			return nil, err
		}
		result["comparison"] = other
		rt := result["totals"].(map[string]any)
		ot := other["totals"].(map[string]any)
		diff := map[string]any{}
		for _, key := range []string{"income", "expense", "balance", "transfer"} {
			diff[key] = rt[key].(float64) - ot[key].(float64)
		}
		diff["transaction_count"] = rt["transaction_count"].(int) - ot["transaction_count"].(int)
		result["difference"] = diff
	}
	after, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	if after != baseline {
		return nil, ValueError("REVISION_CONFLICT: data changed during analysis; retry")
	}
	out := result
	out["ledger_id"] = ledgerArg
	out["currency"] = led.Currency
	out["revision"] = baseline
	out["filters"] = txFilterDump(filters)
	out["time_zone"] = zoneName
	out["group_by"] = groupBy
	out["calculation"] = map[string]any{
		"amount":     "native_amount or amount in ledger base currency",
		"transfer":   "excluded from income/expense; transfer numeric subtotal includes known base-currency amounts only, transfer_by_currency preserves every original amount",
		"refunds":    "no automatic pairing or netting across months",
		"tag_groups": "overlap when a transaction has several tags",
		"date_to":    "local dates inclusive; timestamp boundaries exclusive",
	}
	var dateFrom, dateTo any
	if filters.DateFrom != nil {
		dateFrom = *filters.DateFrom
	}
	if filters.DateTo != nil {
		dateTo = *filters.DateTo
	}
	out["drill_down"] = map[string]any{
		"tool": "list_transactions", "ledger_id": ledgerArg,
		"date_from": dateFrom, "date_to": dateTo,
		"time_zone": zoneName, "revision": baseline,
	}
	return out, nil
}

var (
	_ = sql.ErrNoRows
	_ = json.Marshal
)
