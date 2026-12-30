package mcp

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"mime"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	mcpDefaultTag      = "MCP"
	mcpDefaultTagColor = "#00BCD4"
	batchChunkSize     = 50
	bulkMaxTotal       = 200
)

// positiveAmount 对齐上游 schemas.positive_amount / PositiveMoney。
func positiveAmount(value any) (float64, error) {
	if _, isBool := value.(bool); isBool {
		return 0, ValueError("amount must be a number, not a boolean")
	}
	var f float64
	switch v := value.(type) {
	case float64:
		f = v
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, ValueError("amount must be a number")
		}
		f = parsed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, ValueError("amount must be a number")
		}
		f = parsed
	default:
		return 0, ValueError("amount must be a number")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, ValueError("amount must be finite")
	}
	if f <= 0 {
		return 0, ValueError("amount must be greater than 0")
	}
	return f, nil
}

type dictEntry struct {
	SyncID, Name, Kind, Currency string
}

func (s *Service) dictionaryEntry(ctx context.Context, q queryer, table, owner, name, identifier, kind string) (*dictEntry, error) {
	if name == "" && identifier == "" {
		return nil, nil
	}
	modelName := "UserCategoryProjection"
	if table == "account" {
		modelName = "UserAccountProjection"
	}
	query := ""
	args := []any{owner}
	if table == "category" {
		query = `SELECT sync_id, COALESCE(name,''), COALESCE(kind,''), '' FROM user_category_projection WHERE user_id = ?`
	} else {
		query = `SELECT sync_id, COALESCE(name,''), '', COALESCE(currency,'') FROM user_account_projection WHERE user_id = ?`
	}
	if identifier != "" {
		query += " AND sync_id = ?"
		args = append(args, identifier)
	} else {
		query += " AND name = ?"
		args = append(args, name)
	}
	if kind != "" && table == "category" {
		query += " AND kind = ?"
		args = append(args, kind)
	}
	query += " LIMIT 2"
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var found []dictEntry
	for rows.Next() {
		var e dictEntry
		if err := rows.Scan(&e.SyncID, &e.Name, &e.Kind, &e.Currency); err != nil {
			return nil, err
		}
		found = append(found, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		ref := identifier
		if ref == "" {
			ref = name
		}
		return nil, ValueError("%s not found: %s", modelName, ref)
	}
	if len(found) != 1 {
		return nil, ValueError("Ambiguous %s: '%s'; use its id", modelName, name)
	}
	if name != "" && found[0].Name != name {
		return nil, ValueError("Name and identifier refer to different entities")
	}
	return &found[0], nil
}

// resolveTransactionAttachments 对齐上游 mcp/attachments.py。
func (s *Service) resolveTransactionAttachments(ctx context.Context, q queryer, ledgerID string, raw any) ([]any, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, ValueError("attachments must contain non-empty uploaded file IDs")
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		str, ok := item.(string)
		if !ok || strings.TrimSpace(str) == "" {
			return nil, ValueError("attachments must contain non-empty uploaded file IDs")
		}
		ids = append(ids, strings.TrimSpace(str))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return nil, ValueError("Duplicate attachment file IDs are not allowed")
		}
		seen[id] = true
	}
	if len(ids) == 0 {
		return []any{}, nil
	}
	args := make([]any, 0, len(ids)+1)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, ledgerID)
	rows, err := q.QueryContext(ctx, `SELECT id, file_name, size_bytes, mime_type, sha256
		FROM attachment_files WHERE id IN (`+placeholders(len(ids))+`)
		AND ledger_id = ? AND attachment_kind = 'transaction'`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type fileRow struct {
		name, mime, sha sql.NullString
		size            int64
	}
	found := map[string]fileRow{}
	for rows.Next() {
		var id string
		var fr fileRow
		if err := rows.Scan(&id, &fr.name, &fr.size, &fr.mime, &fr.sha); err != nil {
			return nil, err
		}
		found[id] = fr
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) != len(ids) {
		return nil, ValueError("Attachment not found in the target ledger; upload it there first")
	}
	out := make([]any, 0, len(ids))
	for index, id := range ids {
		fr := found[id]
		original := "attachment.bin"
		if fr.name.Valid && fr.name.String != "" {
			original = fr.name.String
		}
		var mimeVal any
		if fr.mime.Valid {
			mimeVal = fr.mime.String
		}
		var shaVal any
		if fr.sha.Valid {
			shaVal = fr.sha.String
		}
		out = append(out, map[string]any{
			"fileName":     id + "_" + original,
			"originalName": original,
			"fileSize":     fr.size,
			"mimeType":     mimeVal,
			"cloudFileId":  id,
			"cloudSha256":  shaVal,
			"sortOrder":    index,
		})
	}
	return out, nil
}

// lookupTagSyncIDs 把标签名解析成 sync_id（owner 用户域，保持输入顺序去重）。
func (s *Service) lookupTagSyncIDs(ctx context.Context, q queryer, ownerID string, names []string) ([]string, error) {
	if len(names) == 0 {
		return []string{}, nil
	}
	args := []any{ownerID}
	for _, n := range names {
		args = append(args, n)
	}
	rows, err := q.QueryContext(ctx, `SELECT name, sync_id FROM user_tag_projection WHERE user_id = ?
		AND name IN (`+placeholders(len(names))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byName := map[string]string{}
	for rows.Next() {
		var name, syncID string
		if err := rows.Scan(&name, &syncID); err != nil {
			return nil, err
		}
		if _, ok := byName[name]; !ok {
			byName[name] = syncID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, n := range names {
		if id, ok := byName[n]; ok && id != "" && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	return out, nil
}

func mergeDefaultTag(tags []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags)+1)
	for _, tag := range tags {
		v := strings.TrimSpace(tag)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if !seen[mcpDefaultTag] {
		out = append(out, mcpDefaultTag)
	}
	return out
}

func (s *Service) ensureMCPTag(ctx context.Context, userID string, ledger *ledgerInfo) {
	step := writeStep{
		Method: "POST",
		Path:   s.apiPrefix() + "/write/ledgers/" + ledger.ExternalID + "/tags",
		Body:   map[string]any{"base_change_id": 0, "name": mcpDefaultTag, "color": mcpDefaultTagColor},
	}
	if _, err := s.callWriteStep(ctx, userID, step); err != nil && s.logger != nil {
		s.logger.Info("mcp: ensure tag fallthrough", "error", err)
	}
}

// buildCurrencyFields 对齐上游 write_tools._build_currency_fields。
func (s *Service) buildCurrencyFields(ctx context.Context, userID, ledgerBase, accountCurrency, currencyArg string, amount float64) map[string]any {
	base := strings.ToUpper(strings.TrimSpace(ledgerBase))
	cc := strings.ToUpper(strings.TrimSpace(currencyArg))
	if cc == "" {
		cc = strings.ToUpper(strings.TrimSpace(accountCurrency))
	}
	if cc == "" {
		cc = base
	}
	if cc == base {
		return map[string]any{}
	}
	var native *float64
	var rateText sql.NullString
	err := s.db().QueryRowContext(ctx, `SELECT rate FROM user_exchange_rate_projection
		WHERE user_id = ? AND base_currency = ? AND quote_currency = ? LIMIT 1`, userID, base, cc).Scan(&rateText)
	if err == nil && rateText.Valid {
		if r, perr := strconv.ParseFloat(strings.TrimSpace(rateText.String), 64); perr == nil && r > 0 {
			v := amount * r
			native = &v
		}
	}
	if native == nil {
		var payloadText string
		err := s.db().QueryRowContext(ctx, `SELECT payload_json FROM exchange_rate_cache WHERE base_currency = ? LIMIT 1`, base).Scan(&payloadText)
		var x float64
		if err == nil {
			var payload map[string]any
			if pyjson.DecodeUseNumber([]byte(payloadText), &payload) == nil {
				raw, ok := payload[cc]
				if !ok {
					raw, ok = payload[strings.ToLower(cc)]
				}
				if ok {
					switch v := raw.(type) {
					case float64:
						x = v
					case json.Number:
						x, _ = v.Float64()
					case string:
						x, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
					}
				}
			}
		}
		v := amount
		if x > 0 {
			v = amount / x
		}
		native = &v
	}
	return map[string]any{"currency_code": cc, "native_amount": *native}
}

// prepareTransaction 对齐上游 transaction_service.prepare_transaction。
func (s *Service) prepareTransaction(ctx context.Context, userID string, ledger *ledgerInfo, raw map[string]any, timeZone string, existing *txRow, addMCPTag bool) (map[string]any, error) {
	partial := existing != nil
	kind := "expense"
	if partial {
		kind = existing.TxType
	}
	if v, ok := raw["tx_type"]; ok && v != nil {
		if str, ok := v.(string); ok && str != "" {
			kind = str
		}
	}
	if kind != "expense" && kind != "income" && kind != "transfer" {
		return nil, ValueError("Invalid tx_type")
	}
	body := map[string]any{"base_change_id": int64(0)}
	if !partial {
		body["tx_type"] = kind
	} else if v, ok := raw["tx_type"]; ok && v != nil {
		body["tx_type"] = kind
	}
	if !partial || (raw["amount"] != nil) {
		amount, err := positiveAmount(raw["amount"])
		if err != nil {
			return nil, err
		}
		body["amount"] = amount
	}
	if v, ok := raw["happened_at"]; ok && v != nil {
		str, ok := v.(string)
		if !ok {
			return nil, ValueError("happened_at must be a non-empty ISO date or datetime")
		}
		parsed, err := s.parseTransactionDatetime(str, timeZone)
		if err != nil {
			return nil, err
		}
		body["happened_at"] = formatISO(parsed)
	} else if !partial {
		body["happened_at"] = formatISO(s.nowUTC())
	}
	if v, ok := raw["note"]; ok && v != nil {
		body["note"] = v
	}
	for _, flag := range []string{"exclude_from_stats", "exclude_from_budget"} {
		if v, ok := raw[flag]; ok && v != nil {
			body[flag] = v
		}
	}
	accountCurrency := ""
	categoryName, _ := raw["category"].(string)
	categoryID, _ := raw["category_id"].(string)
	category, err := s.dictionaryEntry(ctx, s.db(), "category", ledger.UserID, categoryName, categoryID, kind)
	if err != nil {
		return nil, err
	}
	if category != nil {
		body["category_id"] = category.SyncID
		body["category_name"] = category.Name
		body["category_kind"] = kind
	}
	if kind == "transfer" {
		fromID := firstNonEmptyStr(stringArg(raw, "from_account_id"), stringArg(raw, "account_id"))
		fromName := firstNonEmptyStr(stringArg(raw, "from_account"), stringArg(raw, "account"))
		toID := stringArg(raw, "to_account_id")
		toName := stringArg(raw, "to_account")
		if partial && existing.TxType == "transfer" {
			if fromID == "" && fromName == "" && existing.FromAccountSyncID != nil {
				fromID = *existing.FromAccountSyncID
			}
			if toID == "" && toName == "" && existing.ToAccountSyncID != nil {
				toID = *existing.ToAccountSyncID
			}
		}
		source, err := s.dictionaryEntry(ctx, s.db(), "account", ledger.UserID, fromName, fromID, "")
		if err != nil {
			return nil, err
		}
		target, err := s.dictionaryEntry(ctx, s.db(), "account", ledger.UserID, toName, toID, "")
		if err != nil {
			return nil, err
		}
		if source == nil || target == nil {
			return nil, ValueError("Complete transfer requires both from_account_id/from_account and to_account_id/to_account")
		}
		if source.SyncID == target.SyncID {
			return nil, ValueError("Transfer accounts must be different")
		}
		sourceCurrency := source.Currency
		if sourceCurrency == "" {
			sourceCurrency = ledger.Currency
		}
		targetCurrency := target.Currency
		if targetCurrency == "" {
			targetCurrency = ledger.Currency
		}
		if !strings.EqualFold(sourceCurrency, targetCurrency) {
			return nil, ValueError("Transfer accounts must have the same currency")
		}
		body["from_account_id"] = source.SyncID
		body["from_account_name"] = source.Name
		body["to_account_id"] = target.SyncID
		body["to_account_name"] = target.Name
		body["currency_code"] = strings.ToUpper(sourceCurrency)
	} else {
		accountName, _ := raw["account"].(string)
		accountID, _ := raw["account_id"].(string)
		account, err := s.dictionaryEntry(ctx, s.db(), "account", ledger.UserID, accountName, accountID, "")
		if err != nil {
			return nil, err
		}
		if account != nil {
			body["account_id"] = account.SyncID
			body["account_name"] = account.Name
			accountCurrency = account.Currency
		} else if partial && existing.AccountSyncID != nil {
			prev, err := s.dictionaryEntry(ctx, s.db(), "account", ledger.UserID, "", *existing.AccountSyncID, "")
			if err == nil && prev != nil {
				accountCurrency = prev.Currency
			}
		}
	}
	if v, ok := raw["attachments"]; ok && v != nil {
		resolved, err := s.resolveTransactionAttachments(ctx, s.db(), ledger.ID, v)
		if err != nil {
			return nil, err
		}
		body["attachments"] = resolved
	}
	if !partial || raw["tags"] != nil {
		tags := argStringsFromValue(raw["tags"])
		if !partial && addMCPTag {
			tags = mergeDefaultTag(tags)
		}
		if tags == nil {
			tags = []string{}
		}
		body["tags"] = tags
		tagIDs, err := s.lookupTagSyncIDs(ctx, s.db(), ledger.UserID, tags)
		if err != nil {
			return nil, err
		}
		body["tag_ids"] = tagIDs
	}
	if kind != "transfer" && (!partial || raw["amount"] != nil || raw["currency"] != nil || raw["native_amount"] != nil) {
		amount := 0.0
		if v, ok := body["amount"]; ok {
			amount, _ = v.(float64)
		} else if partial {
			amount = existing.Amount
		}
		rawCurrency := stringArg(raw, "currency")
		currency := rawCurrency
		if currency == "" && partial && existing.CurrencyCode != nil {
			currency = *existing.CurrencyCode
		}
		if v, ok := raw["native_amount"]; ok && v != nil {
			native, err := positiveAmount(v)
			if err != nil {
				return nil, err
			}
			cc := firstNonEmptyStr(currency, accountCurrency, ledger.Currency)
			body["currency_code"] = strings.ToUpper(cc)
			body["native_amount"] = native
		} else if partial && existing.NativeAmount != nil && existing.Amount != 0 && rawCurrency == "" {
			if existing.CurrencyCode != nil {
				body["currency_code"] = *existing.CurrencyCode
			} else {
				body["currency_code"] = nil
			}
			body["native_amount"] = *existing.NativeAmount * amount / existing.Amount
		} else {
			maps.Copy(body, s.buildCurrencyFields(ctx, userID, ledger.Currency, accountCurrency, currency, amount))
		}
	}
	if partial {
		if v, ok := raw["expected_revision"]; ok && v != nil {
			if n, ok := jsonInt(v); ok {
				body["expected_revision"] = n
			}
		}
	}
	return body, nil
}

func stringArg(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func argStringsFromValue(raw any) []string {
	if raw == nil {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		if ss, ok := raw.([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if str, ok := item.(string); ok {
			out = append(out, str)
		}
	}
	return out
}

// validateBatchItem 对齐上游 schemas.BatchTransactionItem（金额有限正数、类型、extra=forbid 已由 schema 校验）。
func validateBatchItem(raw map[string]any) (map[string]any, error) {
	item := make(map[string]any, len(raw))
	maps.Copy(item, raw)
	amount, err := positiveAmount(raw["amount"])
	if err != nil {
		return nil, err
	}
	item["amount"] = amount
	if v, ok := raw["native_amount"]; ok && v != nil {
		native, err := positiveAmount(v)
		if err != nil {
			return nil, err
		}
		item["native_amount"] = native
	}
	txType := "expense"
	if v, ok := raw["tx_type"]; ok && v != nil {
		str, ok := v.(string)
		if !ok {
			return nil, ValueError("tx_type must be a string")
		}
		txType = str
	}
	if txType != "expense" && txType != "income" && txType != "transfer" {
		return nil, ValueError("tx_type must be expense, income or transfer")
	}
	item["tx_type"] = txType
	for _, key := range []string{
		"happened_at", "note", "category", "account", "currency", "category_id",
		"account_id", "from_account_id", "to_account_id", "from_account", "to_account",
	} {
		if v, ok := raw[key]; ok && v != nil {
			if _, ok := v.(string); !ok {
				return nil, ValueError("%s must be a string", key)
			}
		}
	}
	for _, key := range []string{"tags", "attachments"} {
		if v, ok := raw[key]; ok && v != nil {
			if ss, ok := v.([]string); ok {
				list := make([]any, len(ss))
				for i, s := range ss {
					list[i] = s
				}
				item[key] = list
				continue
			}
			list, ok := v.([]any)
			if !ok {
				return nil, ValueError("%s must be a list of strings", key)
			}
			for _, entry := range list {
				if _, ok := entry.(string); !ok {
					return nil, ValueError("%s must be a list of strings", key)
				}
			}
		}
	}
	for _, key := range []string{"exclude_from_stats", "exclude_from_budget"} {
		if v, ok := raw[key]; ok && v != nil {
			if _, ok := v.(bool); !ok {
				return nil, ValueError("%s must be a boolean", key)
			}
		}
	}
	return item, nil
}

func pythonListRepr(items []string) string {
	sorted := append([]string(nil), items...)
	sort.Strings(sorted)
	quoted := make([]string, len(sorted))
	for i, s := range sorted {
		quoted[i] = "'" + strings.ReplaceAll(s, "'", "\\'") + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// transactionRow 对齐上游 transaction_service.transaction_row。
func (s *Service) transactionRow(ctx context.Context, q queryer, userID, syncID, ledgerID string) (*txRow, *ledgerInfo, error) {
	ledgers, err := s.visibleLedgers(ctx, q, userID)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(ledgers))
	byID := map[string]ledgerInfo{}
	for _, led := range ledgers {
		if ledgerID != "" && led.ExternalID != ledgerID {
			continue
		}
		ids = append(ids, led.ID)
		byID[led.ID] = led
	}
	if len(ids) == 0 {
		return nil, nil, ValueError("Transaction not found or identifier is ambiguous; specify ledger_id")
	}
	args := make([]any, 0, len(ids)+1)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, syncID)
	rows, err := queryTxRows(ctx, q, "SELECT "+txColumns+" FROM read_tx_projection WHERE ledger_id IN ("+
		placeholders(len(ids))+") AND sync_id = ? LIMIT 2", args...)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) != 1 {
		return nil, nil, ValueError("Transaction not found or identifier is ambiguous; specify ledger_id")
	}
	led, ok := byID[rows[0].LedgerID]
	if !ok {
		return nil, nil, ValueError("Transaction not found or identifier is ambiguous; specify ledger_id")
	}
	return &rows[0], &led, nil
}

// createMany 对齐上游 transaction_service.create_many。
func (s *Service) createMany(ctx context.Context, userID string, transactions []map[string]any, ledgerID, timeZone, idempotencyKey string, single, addMCPTag bool) (map[string]any, error) {
	if len(transactions) < 1 || len(transactions) > bulkMaxTotal {
		return nil, ValueError("transactions must contain 1..200 entries")
	}
	rawRequest := map[string]any{
		"transactions": transactions,
		"ledger_id":    nilIfEmpty(ledgerID),
		"time_zone":    nilIfEmpty(timeZone),
		"single":       single,
	}
	key := idempotencyKey
	if key == "" {
		key = newUUID()
	}
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		return nil, ValueError("idempotency_key must be a non-empty string of at most 128 characters")
	}
	kind := "create_transactions"
	if single {
		kind = "create_transaction"
	}
	prior, err := s.findOperation(ctx, userID, key, rawRequest, kind, "")
	if err != nil {
		return nil, err
	}
	led, status, err := s.resolveWriteLedger(ctx, s.db(), userID, ledgerID)
	if err != nil {
		return nil, err
	}
	if status != nil {
		return status, nil
	}
	var outcome map[string]any
	if prior != nil {
		if prior.LedgerID != led.ID {
			return nil, ValueError("Operation ledger no longer matches")
		}
		outcome, err = s.executeOperation(ctx, prior, userID)
		if err != nil {
			return nil, err
		}
	} else {
		categories := map[string]bool{}
		accounts := map[string]bool{}
		for _, item := range transactions {
			if v, ok := item["category"].(string); ok && v != "" {
				categories[v] = true
			}
			for _, k := range []string{"account", "from_account", "to_account"} {
				if v, ok := item[k].(string); ok && v != "" {
					accounts[v] = true
				}
			}
		}
		if len(categories) > 0 {
			found := map[string]bool{}
			args := []any{led.UserID}
			names := make([]string, 0, len(categories))
			for name := range categories {
				names = append(names, name)
				args = append(args, name)
			}
			rows, err := s.db().QueryContext(ctx, `SELECT name FROM user_category_projection WHERE user_id = ? AND name IN (`+placeholders(len(names))+`)`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					_ = rows.Close()
					return nil, err
				}
				found[name] = true
			}
			_ = rows.Close()
			var missing []string
			for name := range categories {
				if !found[name] {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				return nil, ValueError("Unknown categories: %s. Use existing category names (call list_categories) or create them first.", pythonListRepr(missing))
			}
		}
		if len(accounts) > 0 {
			found := map[string]bool{}
			args := []any{led.UserID}
			names := make([]string, 0, len(accounts))
			for name := range accounts {
				names = append(names, name)
				args = append(args, name)
			}
			rows, err := s.db().QueryContext(ctx, `SELECT name FROM user_account_projection WHERE user_id = ? AND name IN (`+placeholders(len(names))+`)`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					_ = rows.Close()
					return nil, err
				}
				found[name] = true
			}
			_ = rows.Close()
			var missing []string
			for name := range accounts {
				if !found[name] {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				return nil, ValueError("Unknown accounts: %s. Use existing account names (call list_accounts).", pythonListRepr(missing))
			}
		}
		normalized := make([]map[string]any, 0, len(transactions))
		for index, raw := range transactions {
			item, err := validateBatchItem(raw)
			if err != nil {
				return nil, ValueError("transactions[%d]: %s", index, err.Error())
			}
			body, err := s.prepareTransaction(ctx, userID, led, item, timeZone, nil, addMCPTag)
			if err != nil {
				return nil, ValueError("transactions[%d]: %s", index, err.Error())
			}
			normalized = append(normalized, body)
		}
		if addMCPTag && led.UserID == userID {
			var count int
			if err := s.db().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_tag_projection WHERE user_id = ? AND name = ?`, led.UserID, mcpDefaultTag).Scan(&count); err != nil {
				return nil, err
			}
			if count == 0 {
				s.ensureMCPTag(ctx, userID, led)
			}
			for _, body := range normalized {
				tagIDs, err := s.lookupTagSyncIDs(ctx, s.db(), led.UserID, argStringsFromValue(body["tags"]))
				if err != nil {
					return nil, err
				}
				body["tag_ids"] = tagIDs
			}
		}
		root := s.apiPrefix() + "/write/ledgers/" + led.ExternalID + "/transactions"
		steps := make([]writeStep, 0)
		if single {
			steps = append(steps, writeStep{Method: "POST", Path: root, Body: normalized[0]})
		} else {
			items := make([]any, 0, len(normalized))
			for _, body := range normalized {
				item := make(map[string]any, len(body))
				for k, v := range body {
					if k != "base_change_id" {
						item[k] = v
					}
				}
				items = append(items, item)
			}
			for start := 0; start < len(items); start += batchChunkSize {
				end := min(start+batchChunkSize, len(items))
				steps = append(steps, writeStep{
					Method: "POST", Path: root + "/batch",
					Body: map[string]any{
						"base_change_id":  int64(0),
						"transactions":    items[start:end],
						"auto_ai_tag":     false,
						"extra_tag_name":  nil,
						"attach_image_id": nil,
						"locale":          "zh",
					},
				})
			}
		}
		row, err := s.saveOperation(ctx, userID, led.ID, key, kind, rawRequest, steps)
		if err != nil {
			return nil, err
		}
		outcome, err = s.executeOperation(ctx, row, userID)
		if err != nil {
			return nil, err
		}
	}
	outcome["ledger"] = led.Name
	outcome["ledger_id"] = led.ExternalID
	syncIDs := sliceFromAny(outcome["sync_ids"])
	outcome["created_count"] = len(syncIDs)
	if outcome["status"] == "completed" {
		outcome["status"] = "created"
	}
	if single && len(syncIDs) > 0 {
		syncID, _ := syncIDs[0].(string)
		rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?", led.ID, syncID)
		if err == nil && len(rows) == 1 {
			tx := rows[0]
			outcome["sync_id"] = tx.SyncID
			outcome["amount"] = tx.Amount
			outcome["tx_type"] = tx.TxType
			outcome["happened_at"] = formatISO(tx.HappenedAt)
			if transactions[0]["attachments"] != nil {
				attachments := []any{}
				if tx.AttachmentsJSON != nil && strings.TrimSpace(*tx.AttachmentsJSON) != "" {
					_ = pyjson.DecodeUseNumber([]byte(*tx.AttachmentsJSON), &attachments)
				}
				outcome["attachments"] = attachments
			}
		}
	}
	return outcome, nil
}

func nilIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// updateOne 对齐上游 transaction_service.update_one。
func (s *Service) updateOne(ctx context.Context, userID, syncID, ledgerID string, raw map[string]any) (map[string]any, error) {
	existing, led, err := s.transactionRow(ctx, s.db(), userID, syncID, ledgerID)
	if err != nil {
		return nil, err
	}
	timeZone := stringArg(raw, "time_zone")
	body, err := s.prepareTransaction(ctx, userID, led, raw, timeZone, existing, false)
	if err != nil {
		return nil, err
	}
	path := s.apiPrefix() + "/write/ledgers/" + led.ExternalID + "/transactions/" + syncID
	result, err := s.callWriteStep(ctx, userID, writeStep{Method: "PATCH", Path: path, Body: body})
	if err != nil {
		return nil, err
	}
	// updated 的键顺序对齐上游 prepare_transaction 的 body 插入序（按是否转账分两套）。
	kind, _ := body["tx_type"].(string)
	if kind == "" {
		kind = existing.TxType
	}
	common := []string{
		"tx_type", "amount", "happened_at", "note", "exclude_from_stats", "exclude_from_budget",
		"category_id", "category_name", "category_kind",
	}
	var order []string
	if kind == "transfer" {
		order = append(common, "from_account_id", "from_account_name", "to_account_id", "to_account_name",
			"currency_code", "attachments", "tags", "tag_ids")
	} else {
		order = append(common, "account_id", "account_name", "attachments", "tags", "tag_ids",
			"currency_code", "native_amount")
	}
	updated := make([]any, 0, len(body))
	seen := map[string]bool{}
	for _, key := range order {
		if _, ok := body[key]; ok && key != "base_change_id" && key != "expected_revision" {
			updated = append(updated, key)
			seen[key] = true
		}
	}
	for key := range body {
		if !seen[key] && key != "base_change_id" && key != "expected_revision" {
			updated = append(updated, key)
		}
	}
	out := map[string]any{
		"sync_id":   syncID,
		"ledger_id": led.ExternalID,
		"updated":   updated,
		"_meta":     result,
	}
	if v, ok := body["attachments"]; ok {
		out["attachments"] = v
	}
	return out, nil
}

// ---------- 基础写工具 handlers ----------

func (s *Service) toolUploadAttachment(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	fileName := argString(args, "file_name")
	if strings.TrimSpace(fileName) == "" {
		return nil, ValueError("file_name must not be empty")
	}
	maxBytes := int64(64 << 20)
	if s.opts.Config != nil && s.opts.Config.AttachmentMaxUploadBytes > 0 {
		maxBytes = s.opts.Config.AttachmentMaxUploadBytes
	}
	if s.opts.Attachments != nil && s.opts.Attachments.MaxUploadBytes() > 0 {
		maxBytes = s.opts.Attachments.MaxUploadBytes()
	}
	var staged *attach.StagedUpload
	var data []byte
	rawContent, simpleContent := rawArgumentContentBase64(call.RawArguments)
	if simpleContent && s.opts.Attachments != nil {
		if int64(len(rawContent)) > 4*((maxBytes+2)/3) {
			return nil, ValueError("Attachment upload too large")
		}
		decodedLen, ok := validateStandardBase64(rawContent)
		if !ok {
			return nil, ValueError(uploadAttachmentBase64Error)
		}
		if decodedLen == 0 {
			return nil, ValueError("Attachment file is empty")
		}
		if decodedLen > maxBytes {
			return nil, ValueError("Attachment upload too large")
		}
		var err error
		staged, err = s.opts.Attachments.NewStagedUpload()
		if err != nil {
			return nil, err
		}
		defer staged.Cleanup()
		if err := decodeValidatedBase64(staged, rawContent); err != nil {
			if errors.Is(err, errInvalidBase64) {
				return nil, ValueError(uploadAttachmentBase64Error)
			}
			return nil, err
		}
		if err := staged.Close(); err != nil {
			return nil, err
		}
	} else {
		encoded := argString(args, "content_base64")
		if simpleContent {
			encoded = string(rawContent)
		}
		if int64(len(encoded)) > 4*((maxBytes+2)/3) {
			return nil, ValueError("Attachment upload too large")
		}
		if strings.ContainsAny(encoded, " \t\r\n") {
			return nil, ValueError(uploadAttachmentBase64Error)
		}
		var err error
		data, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, ValueError(uploadAttachmentBase64Error)
		}
		if len(data) == 0 {
			return nil, ValueError("Attachment file is empty")
		}
		if int64(len(data)) > maxBytes {
			return nil, ValueError("Attachment upload too large")
		}
	}
	led, status, err := s.resolveWriteLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if status != nil {
		return status, nil
	}
	// 共享账本附件上传仅 owner/editor；viewer 严格只读。
	if led != nil && !store.CanWriteLedgerRole(led.Role) {
		return nil, ValueError("Insufficient ledger role")
	}
	if s.opts.Attachments == nil {
		return nil, newMCPRequestError(503, "attachment service is not configured")
	}
	mimeType := argString(args, "mime_type")
	if mimeType == "" {
		if guessed := mime.TypeByExtension(strings.ToLower(filepath.Ext(fileName))); guessed != "" {
			if parsed, _, perr := mime.ParseMediaType(guessed); perr == nil {
				mimeType = parsed
			}
		}
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var row *attach.Attachment
	if staged != nil {
		row, err = s.opts.Attachments.CommitStagedUpload(ctx, call.Auth.UserID, led.ExternalID, fileName, mimeType, staged)
	} else {
		row, err = s.opts.Attachments.Upload(ctx, call.Auth.UserID, led.ExternalID, fileName, mimeType, data)
	}
	if err != nil {
		switch {
		case errors.Is(err, attach.ErrLedgerNotFound):
			return nil, ValueError("Ledger not found")
		case errors.Is(err, attach.ErrFileEmpty):
			return nil, ValueError("Attachment file is empty")
		case errors.Is(err, attach.ErrUploadTooLarge):
			return nil, ValueError("Attachment upload too large")
		}
		return nil, err
	}
	var mimeVal any
	if row.MimeType.Valid {
		mimeVal = row.MimeType.String
	}
	var fileNameVal any
	if row.FileName.Valid {
		fileNameVal = row.FileName.String
	}
	return map[string]any{
		"file_id":    row.ID,
		"ledger_id":  led.ExternalID,
		"sha256":     row.SHA256,
		"size":       row.SizeBytes,
		"mime_type":  mimeVal,
		"file_name":  fileNameVal,
		"created_at": formatISO(row.CreatedAt),
	}, nil
}

func copyArgsWithout(args map[string]any, skip ...string) map[string]any {
	skipSet := map[string]bool{}
	for _, k := range skip {
		skipSet[k] = true
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if !skipSet[k] {
			out[k] = v
		}
	}
	return out
}

func (s *Service) toolCreateTransaction(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	raw := copyArgsWithout(args, "ledger_id", "time_zone", "idempotency_key")
	return s.createMany(ctx, call.Auth.UserID, []map[string]any{raw}, argString(args, "ledger_id"), argString(args, "time_zone"), argString(args, "idempotency_key"), true, true)
}

func (s *Service) toolCreateTransactions(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	rawList, _ := args["transactions"].([]any)
	items := make([]map[string]any, 0, len(rawList))
	for _, raw := range rawList {
		if m, ok := raw.(map[string]any); ok {
			items = append(items, m)
		}
	}
	if len(items) < 1 || len(items) > bulkMaxTotal {
		return nil, ValueError("transactions must contain 1..200 entries")
	}
	return s.createMany(ctx, call.Auth.UserID, items, argString(args, "ledger_id"), argString(args, "time_zone"), argString(args, "idempotency_key"), false, true)
}

func (s *Service) toolUpdateTransaction(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	raw := copyArgsWithout(args, "sync_id", "ledger_id")
	return s.updateOne(ctx, call.Auth.UserID, argString(args, "sync_id"), argString(args, "ledger_id"), raw)
}

func (s *Service) toolDeleteTransaction(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	syncID := argString(args, "sync_id")
	if !argBool(args, "confirm", false) {
		return map[string]any{
			"status": "confirmation_required", "sync_id": syncID,
			"message": "Confirm deletion with the user, then call with confirm=true",
		}, nil
	}
	_, led, err := s.transactionRow(ctx, s.db(), call.Auth.UserID, syncID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	body := map[string]any{"base_change_id": int64(0)}
	if v, ok := args["expected_revision"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			body["expected_revision"] = n
		}
	}
	path := s.apiPrefix() + "/write/ledgers/" + led.ExternalID + "/transactions/" + syncID
	if _, err := s.callWriteStep(ctx, call.Auth.UserID, writeStep{Method: "DELETE", Path: path, Body: body}); err != nil {
		return nil, err
	}
	return map[string]any{"status": "deleted", "sync_id": syncID, "ledger_id": led.ExternalID}, nil
}

func (s *Service) toolCreateCategory(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	kind := argString(args, "kind")
	if kind == "" {
		kind = "expense"
	}
	if kind != "expense" && kind != "income" && kind != "transfer" {
		return nil, ValueError("Invalid kind: %s", kind)
	}
	led, status, err := s.resolveWriteLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if status != nil {
		return status, nil
	}
	name := argString(args, "name")
	parentName := argString(args, "parent_name")
	body := map[string]any{
		"base_change_id": int64(0),
		"name":           name,
		"kind":           kind,
		"level":          1,
	}
	if parentName != "" {
		body["level"] = 2
		body["parent_name"] = parentName
	}
	if icon := argString(args, "icon"); icon != "" {
		body["icon"] = icon
	}
	path := s.apiPrefix() + "/write/ledgers/" + led.ExternalID + "/categories"
	result, err := s.callWriteStep(ctx, call.Auth.UserID, writeStep{Method: "POST", Path: path, Body: body})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"sync_id": result["entity_id"], "name": name, "kind": kind, "_meta": result,
	}, nil
}

func (s *Service) toolUpdateBudget(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	amount, _ := argFloat(args, "amount")
	if amount <= 0 {
		return nil, ValueError("amount must be positive")
	}
	budgetID := argString(args, "budget_id")
	var ledgerInternal string
	err := s.db().QueryRowContext(ctx, `SELECT ledger_id FROM read_budget_projection WHERE user_id = ? AND sync_id = ?`,
		call.Auth.UserID, budgetID).Scan(&ledgerInternal)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ValueError("Budget not found: %s", budgetID)
	}
	if err != nil {
		return nil, err
	}
	led, err := s.ledgerByInternalID(ctx, s.db(), ledgerInternal)
	if err != nil {
		return nil, err
	}
	if led == nil {
		return nil, ValueError("Ledger missing for this budget")
	}
	path := s.apiPrefix() + "/write/ledgers/" + led.ExternalID + "/budgets/" + budgetID
	result, err := s.callWriteStep(ctx, call.Auth.UserID, writeStep{
		Method: "PATCH", Path: path, Body: map[string]any{"base_change_id": int64(0), "amount": amount},
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"sync_id": budgetID, "amount": amount, "_meta": result}, nil
}

func (s *Service) toolParseAndCreateFromText(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	led, status, err := s.resolveWriteLedger(ctx, s.db(), userID, argString(args, "ledger_id"))
	if err != nil {
		return nil, err
	}
	if status != nil {
		return status, nil
	}
	if s.opts.AIService == nil {
		return nil, newMCPRequestError(503, "AI service is not configured")
	}
	ledgerExternal := led.ExternalID
	result, apiErr := s.opts.AIService.ParseTxText(ctx, userID, ai.ParseTxTextInput{Text: argString(args, "text"), LedgerID: &ledgerExternal, Locale: "zh"})
	if apiErr != nil {
		return nil, newMCPRequestError(apiErr.Status, apiErr.Message)
	}
	parsed := mapFromAny(result)
	drafts := result.TxDrafts
	if len(drafts) == 0 {
		return map[string]any{"status": "parse_failed", "message": "AI did not extract any draft", "parsed": parsed}, nil
	}
	draft := drafts[0]
	if draft.Amount == 0 || math.IsNaN(draft.Amount) || math.IsInf(draft.Amount, 0) {
		return map[string]any{"status": "parse_failed", "message": "No valid amount in draft", "parsed": parsed}, nil
	}
	txType := draft.Type
	if txType == "" {
		txType = "expense"
	}
	note := draft.Note
	if note == "" {
		note = argString(args, "text")
	}
	raw := map[string]any{
		"amount":      math.Abs(draft.Amount),
		"tx_type":     txType,
		"category":    nilIfEmpty(draft.CategoryName),
		"account":     nilIfEmpty(draft.AccountName),
		"happened_at": draft.HappenedAt,
		"note":        note,
		"currency":    nilIfEmpty(strings.ToUpper(strings.TrimSpace(draft.Currency))),
	}
	created, err := s.createMany(ctx, userID, []map[string]any{raw}, ledgerExternal, "", "", true, true)
	if err != nil {
		return nil, err
	}
	draftMap := mapFromAny(draft)
	return map[string]any{"status": "created", "parsed": draftMap, "transaction": created}, nil
}

var _ = time.Now
