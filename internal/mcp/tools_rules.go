package mcp

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// ---------- review / classification ----------

func (s *Service) toolSaveReviewItem(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	led, err := s.requireLedger(ctx, s.db(), userID, argString(args, "ledger_id"), true, false)
	if err != nil {
		return nil, err
	}
	data, _ := args["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	data = cloneMapJSON(data)
	if v, ok := data["transaction_ids"]; !ok || v == nil {
		data["transaction_ids"] = []any{}
	}
	ids := argStringList(data, "transaction_ids")
	if len(ids) > 0 {
		args2 := []any{led.ID}
		for _, id := range ids {
			args2 = append(args2, id)
		}
		rows, err := s.db().QueryContext(ctx, `SELECT sync_id FROM read_tx_projection WHERE ledger_id = ?
			AND sync_id IN (`+placeholders(len(ids))+`)`, args2...)
		if err != nil {
			return nil, err
		}
		found := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			found[id] = true
		}
		_ = rows.Close()
		if len(found) != len(uniqueStrings(ids)) {
			return nil, ValueError("A related transaction was not found in this ledger")
		}
	}
	status := stringArg(data, "status")
	if status == "" {
		status = "open"
	}
	var expected *int64
	if v, ok := args["expected_revision"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			expected = &n
		}
	}
	return s.saveRecord(ctx, userID, led, saveRecordOptions{
		kind: "review_item", data: data, recordID: argString(args, "record_id"),
		expectedRevision: expected, status: status,
	})
}

func uniqueStrings(in []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range in {
		out[v] = true
	}
	return out
}

func (s *Service) toolSaveClassificationRule(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	data, _ := args["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	data = cloneMapJSON(data)
	if v, ok := data["except_sync_ids"]; !ok || v == nil {
		data["except_sync_ids"] = []any{}
	}
	confirmed := argBool(data, "confirmed", false)
	if confirmed && !argBool(args, "confirm", false) {
		return map[string]any{"status": "confirmation_required"}, nil
	}
	hasCondition := stringArg(data, "note_contains") != "" || stringArg(data, "account_id") != "" || data["min_amount"] != nil || data["max_amount"] != nil
	if !hasCondition {
		return nil, ValueError("A rule needs at least one matching condition")
	}
	minAmount, hasMin := argFloat(data, "min_amount")
	maxAmount, hasMax := argFloat(data, "max_amount")
	if hasMin && hasMax && minAmount > maxAmount {
		return nil, ValueError("Invalid amount range")
	}
	led, err := s.requireLedger(ctx, s.db(), userID, argString(args, "ledger_id"), true, false)
	if err != nil {
		return nil, err
	}
	txType := stringArg(data, "tx_type")
	if txType == "" {
		txType = "expense"
	}
	if _, err := s.dictionaryEntry(ctx, s.db(), "category", led.UserID, "", stringArg(data, "category_id"), txType); err != nil {
		return nil, err
	}
	if accountID := stringArg(data, "account_id"); accountID != "" {
		if _, err := s.dictionaryEntry(ctx, s.db(), "account", led.UserID, "", accountID, ""); err != nil {
			return nil, err
		}
	}
	status := "paused"
	if argBool(data, "enabled", true) {
		status = "active"
	}
	var expected *int64
	if v, ok := args["expected_revision"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			expected = &n
		}
	}
	return s.saveRecord(ctx, userID, led, saveRecordOptions{
		kind: "classification_rule", data: data, recordID: argString(args, "record_id"),
		expectedRevision: expected, status: status,
	})
}

func (s *Service) toolApplyClassificationRule(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	ruleID := argString(args, "rule_id")
	expected, _ := jsonInt(args["expected_revision"])
	row, ledger, err := s.loadRecord(ctx, s.db(), userID, ruleID, "classification_rule", true)
	if err != nil {
		return nil, err
	}
	if row.Revision != expected {
		return nil, ValueError("REVISION_CONFLICT: rule changed")
	}
	rule := decodeJSONObject(row.DataJSON)
	if !argBool(rule, "confirmed", false) || row.Status != "active" {
		return nil, ValueError("Rule must be active and user-confirmed")
	}
	where := []string{"ledger_id = ?", "tx_type = ?"}
	params := []any{ledger.ID, stringArg(rule, "tx_type")}
	if v := stringArg(rule, "note_contains"); v != "" {
		where = append(where, `note LIKE ? ESCAPE '\'`)
		params = append(params, likeEscaped(v))
	}
	if v := stringArg(rule, "account_id"); v != "" {
		where = append(where, "account_sync_id = ?")
		params = append(params, v)
	}
	if v, ok := argFloat(rule, "min_amount"); ok {
		where = append(where, "amount >= ?")
		params = append(params, v)
	}
	if v, ok := argFloat(rule, "max_amount"); ok {
		where = append(where, "amount <= ?")
		params = append(params, v)
	}
	if except := argStringList(rule, "except_sync_ids"); len(except) > 0 {
		where = append(where, "sync_id NOT IN ("+placeholders(len(except))+")")
		for _, id := range except {
			params = append(params, id)
		}
	}
	rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE "+
		strings.Join(where, " AND ")+" ORDER BY sync_id ASC LIMIT 201", params...)
	if err != nil {
		return nil, err
	}
	if len(rows) > 200 {
		return nil, ValueError("Rule matches more than 200 transactions; narrow the conditions")
	}
	steps := make([]writeStep, 0, len(rows))
	preview := make([]any, 0, len(rows))
	var ruleTags any
	if v, ok := rule["tags"]; ok {
		ruleTags = v
	}
	for i := range rows {
		tx := rows[i]
		patch, err := s.prepareTransaction(ctx, userID, ledger, map[string]any{
			"category_id": stringArg(rule, "category_id"), "tags": ruleTags, "expected_revision": tx.SourceChangeID,
		}, "", &tx, false)
		if err != nil {
			return nil, err
		}
		steps = append(steps, writeStep{
			Method: "PATCH",
			Path:   s.apiPrefix() + "/write/ledgers/" + ledger.ExternalID + "/transactions/" + tx.SyncID,
			Body:   patch,
		})
		preview = append(preview, map[string]any{
			"sync_id": tx.SyncID, "expected_revision": tx.SourceChangeID,
			"before": serializeTx(tx, tx.CategoryName), "after": patch,
		})
	}
	if !argBool(args, "confirm", false) {
		saved, err := s.saveRecord(ctx, userID, ledger, saveRecordOptions{
			kind: "classification_preview", status: "ready",
			data: map[string]any{"rule_id": ruleID, "rule_revision": expected, "steps": steps, "preview": preview},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"status": "confirmation_required", "preview_id": saved["id"], "items": preview,
			"message": "Use execute_classification_preview with this preview_id after user confirmation",
		}, nil
	}
	return nil, ValueError("Apply the persisted preview with execute_classification_preview; do not recompute targets during confirmation")
}

func (s *Service) toolExecuteClassificationPreview(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	if !argBool(args, "confirm", false) {
		return map[string]any{"status": "confirmation_required"}, nil
	}
	previewID := argString(args, "preview_id")
	row, ledger, err := s.loadRecord(ctx, s.db(), userID, previewID, "classification_preview", true)
	if err != nil {
		return nil, err
	}
	data := decodeJSONObject(row.DataJSON)
	ruleID := stringArg(data, "rule_id")
	rule, _, err := s.loadRecord(ctx, s.db(), userID, ruleID, "classification_rule", false)
	if err != nil {
		return nil, err
	}
	ruleRevision, _ := jsonInt(data["rule_revision"])
	if rule.Revision != ruleRevision || rule.Status != "active" {
		return nil, ValueError("REVISION_CONFLICT: rule changed after preview")
	}
	rawSteps, _ := data["steps"].([]any)
	steps := make([]writeStep, 0, len(rawSteps))
	for _, raw := range rawSteps {
		m, _ := raw.(map[string]any)
		steps = append(steps, stepFromMap(m))
	}
	return s.runWrite(ctx, userID, ledger, "classify", map[string]any{"preview_id": previewID}, steps, "classify:"+previewID)
}

// ---------- recurring rules ----------

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func isoWeekday(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

// occurrence 对齐上游 rule_tools.occurrence：返回该次计划对应的 UTC 瞬间；nil 表示 DST skip/越界。
func (s *Service) occurrence(data map[string]any, index int) (*time.Time, error) {
	rule, _ := data["rule"].(map[string]any)
	anchorRaw, _ := data["anchor_local"].(string)
	anchor, err := parseWallClock(anchorRaw)
	if err != nil {
		return nil, err
	}
	intervalRaw, _ := argFloat(rule, "interval")
	if intervalRaw == 0 {
		intervalRaw = 1
	}
	interval := int(intervalRaw) * index
	frequency := stringArg(rule, "frequency")
	var local time.Time
	if frequency == "daily" || frequency == "weekly" {
		weekly := frequency == "weekly"
		offset := 0
		if weekly {
			dow := isoWeekday(anchor)
			if v, ok := argFloat(rule, "day_of_week"); ok && v != 0 {
				dow = int(v)
			}
			offset = ((dow-isoWeekday(anchor))%7 + 7) % 7
		}
		days := interval
		if weekly {
			days = interval * 7
		}
		local = anchor.AddDate(0, 0, days+offset)
	} else {
		yearly := frequency == "yearly"
		month := int(anchor.Month())
		if yearly {
			if v, ok := argFloat(rule, "month_of_year"); ok && v != 0 {
				month = int(v)
			}
		}
		day := anchor.Day()
		if v, ok := argFloat(rule, "day_of_month"); ok && v != 0 {
			day = int(v)
		}
		m := time.Month(month)
		first := time.Date(anchor.Year(), m, minInt(day, daysInMonth(anchor.Year(), m)),
			anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
		step := 1
		if yearly {
			step = 12
		}
		months := interval * step
		if first.Before(anchor) {
			months += step
		}
		monthIndex := anchor.Year()*12 + month - 1 + months
		year := monthIndex / 12
		month = monthIndex%12 + 1
		if year > 9999 {
			return nil, nil
		}
		m = time.Month(month)
		local = time.Date(year, m, minInt(day, daysInMonth(year, m)),
			anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
	}
	loc, err := time.LoadLocation(stringArg(rule, "time_zone"))
	if err != nil {
		return nil, ValueError("Invalid IANA time zone")
	}
	instants := localizeWall(local, loc)
	if len(instants) == 0 {
		return nil, nil
	}
	if len(instants) == 2 {
		policy := stringArg(rule, "dst_policy")
		if policy == "skip" || policy == "" {
			return nil, nil
		}
		if policy == "second" {
			t := instants[len(instants)-1]
			return &t, nil
		}
		t := instants[0]
		return &t, nil
	}
	t := instants[0]
	return &t, nil
}

// wallClockOffsetSuffix 匹配 anchor_local 末尾的时区标记；occurrence 只用字面墙钟字段，
// 与上游 datetime.fromisoformat(...).replace(tzinfo=None) 一致。
var wallClockOffsetSuffix = regexp.MustCompile(`(?i)(Z|[+-]\d{2}:?\d{2}(?::?\d{2})?)$`)

func parseWallClock(raw string) (time.Time, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, ValueError("Invalid anchor_local")
	}
	if loc := wallClockOffsetSuffix.FindStringIndex(value); loc != nil {
		value = value[:loc[0]]
	}
	parsed, _, err := parseISOTime(value)
	if err != nil {
		return time.Time{}, ValueError("Invalid anchor_local: %s", raw)
	}
	return parsed, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// nextOccurrence 对齐上游 rule_tools.next_occurrence。
func (s *Service) nextOccurrence(data map[string]any, index int, earliest *time.Time) (int, *time.Time, error) {
	rule, _ := data["rule"].(map[string]any)
	var end *time.Time
	if ends := stringArg(rule, "ends_at"); ends != "" {
		boundary, err := s.dateBoundary(ends, true, stringArg(rule, "time_zone"))
		if err != nil {
			return index, nil, err
		}
		end = &boundary
	}
	for range 50000 {
		due, err := s.occurrence(data, index)
		if err != nil {
			return index, nil, err
		}
		if due != nil && end != nil && !due.Before(*end) {
			return index, nil, nil
		}
		if due != nil && (earliest == nil || !due.Before(*earliest)) {
			return index, due, nil
		}
		index++
	}
	return index, nil, ValueError("Recurring schedule exceeds the supported search range")
}

func normalizeRecurringRule(data map[string]any) map[string]any {
	out := cloneMapJSON(data)
	if _, ok := out["interval"]; !ok || out["interval"] == nil {
		out["interval"] = float64(1)
	}
	if _, ok := out["enabled"]; !ok {
		out["enabled"] = true
	}
	if _, ok := out["allow_backfill"]; !ok {
		out["allow_backfill"] = false
	}
	if _, ok := out["dst_policy"]; !ok || out["dst_policy"] == nil || out["dst_policy"] == "" {
		out["dst_policy"] = "skip"
	}
	return out
}

func (s *Service) toolManageRecurringRule(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	action := argString(args, "action")
	recordID := argString(args, "record_id")
	if (action == "create") != (recordID == "") {
		return nil, ValueError("Create requires a new rule; other actions require a record_id")
	}
	if action != "create" && action != "update" && action != "pause" && action != "resume" && action != "delete" {
		return nil, ValueError("Invalid action")
	}
	ledgerID := argString(args, "ledger_id")
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerID, true, false)
	if err != nil {
		return nil, err
	}
	var previous map[string]any
	var previousRow *store.MCPStateRecord
	var expected *int64
	if v, ok := args["expected_revision"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			expected = &n
		}
	}
	if recordID != "" {
		row, _, err := s.loadRecord(ctx, s.db(), userID, recordID, "recurring_rule", true)
		if err != nil {
			return nil, err
		}
		if row.LedgerID != led.ID || row.UserID != userID {
			return nil, ValueError("Only the schedule creator can manage its execution identity")
		}
		if expected == nil || row.Revision != *expected {
			return nil, ValueError("REVISION_CONFLICT: recurring rule changed")
		}
		if row.Status == "deleted" {
			return nil, ValueError("Record not found")
		}
		if row.Status == "executing" {
			return map[string]any{"status": "operation_pending"}, nil
		}
		previous = decodeJSONObject(row.DataJSON)
		previousRow = row
		if action == "update" && row.NextDueAt != nil {
			occurrenceKey := "recurring:" + row.ID + ":" + row.NextDueAt.UTC().Format("20060102T150405Z")
			pending, err := s.opts.Store.GetMCPWriteOperationByKey(ctx, userID, occurrenceKey)
			if err != nil {
				return nil, err
			}
			if pending != nil {
				return map[string]any{
					"status": "operation_pending", "operation_id": pending.ID,
					"message": "Resume the original occurrence with run_due_recurring_rules before changing its schedule payload; pause/delete remain available",
				}, nil
			}
		}
	}
	var payload map[string]any
	var due *time.Time
	var state string
	var index int
	ruleForPreview := map[string]any{}
	if action == "create" || action == "update" {
		rawData, _ := args["data"].(map[string]any)
		if rawData == nil {
			return nil, ValueError("data is required")
		}
		data := normalizeRecurringRule(rawData)
		tzName := stringArg(data, "time_zone")
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			return nil, ValueError("Invalid IANA time zone")
		}
		anchorUTC, err := s.dateBoundary(stringArg(data, "starts_at"), false, tzName)
		if err != nil {
			return nil, err
		}
		if ends := stringArg(data, "ends_at"); ends != "" {
			endBoundary, err := s.dateBoundary(ends, true, tzName)
			if err != nil {
				return nil, err
			}
			if !endBoundary.After(anchorUTC) {
				return nil, ValueError("End must follow start")
			}
		}
		txMap, _ := data["transaction"].(map[string]any)
		txCopy := cloneMapJSON(txMap)
		txCopy["happened_at"] = formatLocalISO(anchorUTC, loc)
		if _, err := s.prepareTransaction(ctx, userID, led, txCopy, "", nil, true); err != nil {
			return nil, err
		}
		payload = map[string]any{}
		maps.Copy(payload, previous)
		payload["rule"] = data
		payload["anchor_local"] = formatLocalISO(anchorUTC, loc)
		payload["execution_owner"] = "cloud"
		executed := float64(0)
		if v, ok := argFloat(previous, "executed_count"); ok {
			executed = v
		}
		payload["executed_count"] = executed
		sameSchedule := false
		if previous != nil {
			prevRule, _ := previous["rule"].(map[string]any)
			sameSchedule = true
			for _, key := range []string{"frequency", "interval", "starts_at", "time_zone", "dst_policy", "day_of_month", "month_of_year", "day_of_week"} {
				if !jsonValueEqual(prevRule[key], data[key]) {
					sameSchedule = false
					break
				}
			}
		}
		startIndex := 0
		if previous != nil && sameSchedule {
			if v, ok := argFloat(previous, "next_index"); ok {
				startIndex = int(v)
			}
		}
		var earliest *time.Time
		allowBackfill := argBool(data, "allow_backfill", false)
		if !allowBackfill && !sameSchedule {
			now := s.nowUTC()
			earliest = &now
		}
		index, due, err = s.nextOccurrence(payload, startIndex, earliest)
		if err != nil {
			return nil, err
		}
		payload["next_index"] = index
		if argBool(data, "enabled", true) && due != nil {
			state = "active"
		} else if due == nil {
			state = "completed"
		} else {
			state = "paused"
		}
		ruleForPreview = data
	} else {
		if previous == nil || previousRow == nil {
			return nil, ValueError("record_id and expected_revision are required")
		}
		payload = cloneMapJSON(previous)
		index, due, err = s.nextOccurrence(payload, intField(previous, "next_index"), nil)
		if err != nil {
			return nil, err
		}
		payload["next_index"] = index
		rule, _ := payload["rule"].(map[string]any)
		if rule == nil {
			rule = map[string]any{}
			payload["rule"] = rule
		}
		rule["enabled"] = action == "resume"
		switch action {
		case "pause":
			state = "paused"
		case "resume":
			if due != nil {
				state = "active"
			} else {
				state = "completed"
			}
		case "delete":
			state = "deleted"
		}
		ruleForPreview = rule
	}
	preview := make([]any, 0, 5)
	nextIndex := index
	previewLoc, _ := time.LoadLocation(stringArg(ruleForPreview, "time_zone"))
	for range 5 {
		var nextDue *time.Time
		nextIndex, nextDue, err = s.nextOccurrence(payload, nextIndex, nil)
		if err != nil {
			return nil, err
		}
		if nextDue == nil {
			break
		}
		if previewLoc != nil {
			preview = append(preview, formatLocalISO(*nextDue, previewLoc))
		} else {
			preview = append(preview, formatISO(*nextDue))
		}
		nextIndex++
	}
	if !argBool(args, "confirm", false) {
		return map[string]any{
			"status": "confirmation_required", "next_occurrences": preview,
			"local_transactions": map[string]any{}, "deleted_transactions": []any{},
			"reviewed_mapping": nil, "execution_owner": "cloud",
			"backfill":   argBool(ruleForPreview, "allow_backfill", false),
			"dst_policy": stringArg(ruleForPreview, "dst_policy"),
		}, nil
	}
	var expectedPtr *int64
	if action != "create" {
		expectedPtr = expected
	}
	saved, err := s.saveRecord(ctx, userID, led, saveRecordOptions{
		kind: "recurring_rule", data: payload, recordID: recordID, expectedRevision: expectedPtr,
		status: state, nextDueAt: due,
	})
	if err != nil {
		return nil, err
	}
	saved["next_occurrences"] = preview
	return saved, nil
}

func intField(m map[string]any, key string) int {
	if v, ok := argFloat(m, key); ok {
		return int(v)
	}
	return 0
}

func jsonValueEqual(a, b any) bool {
	ra, _ := canonicalJSON(a)
	rb, _ := canonicalJSON(b)
	return string(ra) == string(rb)
}

func (s *Service) toolRunDueRecurringRules(ctx context.Context, call *ToolCall) (any, error) {
	userID := call.Auth.UserID
	led, err := s.requireLedger(ctx, s.db(), userID, argString(call.Arguments, "ledger_id"), true, false)
	if err != nil {
		return nil, err
	}
	now := s.nowUTC()
	rows, err := s.db().QueryContext(ctx, `SELECT id FROM mcp_state_records WHERE ledger_id = ? AND user_id = ?
		AND kind = 'recurring_rule' AND status IN ('active','executing') AND next_due_at <= ?
		ORDER BY next_due_at ASC LIMIT 100`, led.ID, userID, store.FormatTime(now))
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	outcomes := make([]any, 0)
	for _, id := range ids {
		results := s.executeDueRules(ctx, now, id, 20)
		for _, r := range results {
			outcomes = append(outcomes, r)
		}
	}
	return map[string]any{"results": outcomes}, nil
}

func errorCodeOf(err error) string {
	if toolErr, ok := errors.AsType[*ToolError](err); ok {
		return toolErr.Kind
	}
	if _, ok := errors.AsType[*MCPRequestError](err); ok {
		return "MCPRequestError"
	}
	return "Error"
}

// executeDueRules 对齐上游 rule_tools.execute_due_rules（调度器入口）。
func (s *Service) executeDueRules(ctx context.Context, now time.Time, onlyRecordID string, limit int) []any {
	now = now.UTC()
	leaseCutoff := s.nowUTC().Add(-5 * time.Minute)
	query := `SELECT id, user_id, ledger_id, kind, revision, status, data_json, next_due_at, created_at, updated_at
		FROM mcp_state_records WHERE kind = 'recurring_rule'
		AND (status = 'active' OR (status = 'executing' AND updated_at < ?))
		AND next_due_at IS NOT NULL AND next_due_at <= ?`
	qargs := []any{store.FormatTime(leaseCutoff), store.FormatTime(now)}
	if onlyRecordID != "" {
		query += " AND id = ?"
		qargs = append(qargs, onlyRecordID)
	}
	query += " ORDER BY next_due_at ASC LIMIT ?"
	qargs = append(qargs, limit)
	rows, err := s.db().QueryContext(ctx, query, qargs...)
	if err != nil {
		return []any{}
	}
	var rules []*store.MCPStateRecord
	for rows.Next() {
		rec, err := scanStateRecord(rows)
		if err != nil {
			continue
		}
		rules = append(rules, rec)
	}
	_ = rows.Close()
	results := make([]any, 0)
	for _, row := range rules {
		func() {
			user, err := s.opts.Store.UserByID(ctx, row.UserID)
			if err != nil || user == nil || !user.IsEnabled {
				return
			}
			led, err := s.ledgerByInternalID(ctx, s.db(), row.LedgerID)
			if err != nil || led == nil {
				return
			}
			if _, err := s.requireLedger(ctx, s.db(), user.ID, led.ExternalID, true, false); err != nil {
				results = append(results, map[string]any{"rule_id": row.ID, "status": "permission_denied"})
				return
			}
			data := decodeJSONObject(row.DataJSON)
			index, due, err := s.nextOccurrence(data, intField(data, "next_index"), nil)
			if err != nil || due == nil || due.After(now) {
				return
			}
			claimTime := s.nowUTC()
			claimed := false
			_ = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET status = 'executing', updated_at = ?
					WHERE id = ? AND revision = ? AND next_due_at = ?
					AND (status = 'active' OR (status = 'executing' AND updated_at < ?))`,
					store.FormatTime(claimTime), row.ID, row.Revision, store.FormatTime(*due), store.FormatTime(leaseCutoff))
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				claimed = n > 0
				return nil
			})
			if !claimed {
				return
			}
			ruleMap, _ := data["rule"].(map[string]any)
			txRaw, _ := ruleMap["transaction"].(map[string]any)
			raw := cloneMapJSON(txRaw)
			raw["happened_at"] = formatISO(*due)
			key := "recurring:" + row.ID + ":" + due.UTC().Format("20060102T150405Z")
			_, hasCreationHash := data["creation_hash"]
			outcome, callErr := s.createMany(ctx, user.ID, []map[string]any{raw}, led.ExternalID, "", key, false, !hasCreationHash)
			if callErr != nil {
				// 失败前若没有 operation 记录，把规则回退为 active 供修复/重试。
				existing, _ := s.opts.Store.GetMCPWriteOperationByKey(ctx, user.ID, key)
				if existing == nil {
					_ = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET status = 'active', updated_at = ?
							WHERE id = ? AND updated_at = ?`, store.FormatTime(s.nowUTC()), row.ID, store.FormatTime(claimTime))
						return err
					})
				}
				results = append(results, map[string]any{"rule_id": row.ID, "status": "failed", "error_code": errorCodeOf(callErr)})
				return
			}
			results = append(results, map[string]any{"rule_id": row.ID, "due": formatISO(*due), "operation": outcome})
			if outcome["status"] != "created" {
				_ = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET status = 'active', updated_at = ?
						WHERE id = ? AND status = 'executing' AND updated_at = ?`,
						store.FormatTime(s.nowUTC()), row.ID, store.FormatTime(claimTime))
					return err
				})
				return
			}
			nextIndex, nextDue, err := s.nextOccurrence(data, index+1, nil)
			if err != nil {
				return
			}
			data["next_index"] = nextIndex
			data["executed_count"] = intField(data, "executed_count") + 1
			data["last_operation_id"] = outcome["operation_id"]
			data["last_due_at"] = formatISO(*due)
			var nextDueArg any
			if nextDue != nil {
				nextDueArg = store.FormatTime(*nextDue)
			}
			status := "active"
			if nextDue == nil {
				status = "completed"
			}
			_ = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET data_json = ?, next_due_at = ?, revision = ?,
					status = ?, updated_at = ? WHERE id = ? AND revision = ? AND updated_at = ? AND status = 'executing'
					AND next_due_at = ?`,
					encodeJSON(data), nextDueArg, row.Revision+1, status, store.FormatTime(s.nowUTC()),
					row.ID, row.Revision, store.FormatTime(claimTime), store.FormatTime(*due))
				return err
			})
		}()
	}
	return results
}

// RunRecurring 是调度器每 30s 调用的入口（处理最多 20 条到期规则）。
func (s *Service) RunRecurring(ctx context.Context, now time.Time) {
	_ = s.executeDueRules(ctx, now, "", 20)
}
