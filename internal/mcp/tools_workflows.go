package mcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// ---------- workflow 读工具（4） ----------

// workflowListFullDataBytes bounds inline list payloads. Smaller records keep
// their existing full data shape; larger records return a per-kind summary
// computed in SQL so list responses never scale with stored data_json size.
const workflowListFullDataBytes = 4096

const workflowListSummarySQL = `CASE WHEN json_valid(data_json) THEN CASE kind
	WHEN 'export' THEN json_object(
		'row_count', json_extract(data_json, '$.row_count'),
		'dataset_revision', json_extract(data_json, '$.dataset_revision'),
		'sha256', json_extract(data_json, '$.sha256'),
		'file_bytes', json_extract(data_json, '$.file_bytes'))
	WHEN 'import_plan' THEN json_object(
		'ready', json_extract(data_json, '$.ready'),
		'base_revision', json_extract(data_json, '$.base_revision'),
		'item_count', CASE WHEN json_type(data_json, '$.items') = 'array' THEN json_array_length(data_json, '$.items') END,
		'error_count', CASE WHEN json_type(data_json, '$.errors') = 'array' THEN json_array_length(data_json, '$.errors') END,
		'operation_id', json_extract(data_json, '$.operation_id'))
	WHEN 'classification_preview' THEN json_object(
		'rule_id', json_extract(data_json, '$.rule_id'),
		'rule_revision', json_extract(data_json, '$.rule_revision'),
		'step_count', CASE WHEN json_type(data_json, '$.steps') = 'array' THEN json_array_length(data_json, '$.steps') END,
		'preview_count', CASE WHEN json_type(data_json, '$.preview') = 'array' THEN json_array_length(data_json, '$.preview') END)
	WHEN 'checkpoint' THEN json_object(
		'account_id', json_extract(data_json, '$.account.account_id'),
		'at', json_extract(data_json, '$.at'),
		'actual_balance', json_extract(data_json, '$.actual_balance'),
		'calculated_balance', json_extract(data_json, '$.calculated_balance'),
		'difference', json_extract(data_json, '$.difference'),
		'reconciled', json_extract(data_json, '$.reconciled'),
		'source_system', json_extract(data_json, '$.source_system'))
	WHEN 'review_item' THEN json_object(
		'status', json_extract(data_json, '$.status'),
		'question', json_extract(data_json, '$.question'),
		'transaction_count', CASE WHEN json_type(data_json, '$.transaction_ids') = 'array'
			THEN json_array_length(data_json, '$.transaction_ids') END)
	WHEN 'classification_rule' THEN json_object(
		'name', json_extract(data_json, '$.name'),
		'enabled', json_extract(data_json, '$.enabled'),
		'confirmed', json_extract(data_json, '$.confirmed'),
		'tx_type', json_extract(data_json, '$.tx_type'),
		'category_id', json_extract(data_json, '$.category_id'),
		'note_contains', json_extract(data_json, '$.note_contains'))
	WHEN 'recurring_rule' THEN json_object(
		'rule', json_extract(data_json, '$.rule'),
		'anchor_local', json_extract(data_json, '$.anchor_local'),
		'executed_count', json_extract(data_json, '$.executed_count'),
		'next_index', json_extract(data_json, '$.next_index'))
	ELSE json_object('keys', (SELECT json_group_array(je.key) FROM json_each(data_json) je))
END ELSE '{}' END`

func (s *Service) toolListWorkflowRecords(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	led, err := s.requireLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"), false, false)
	if err != nil {
		return nil, err
	}
	kind := argString(args, "kind")
	where := " WHERE ledger_id = ? AND kind = ?"
	qargs := []any{led.ID, kind}
	if status := argString(args, "status"); status != "" {
		where += " AND status = ?"
		qargs = append(qargs, status)
	}
	var total int
	if err := s.db().QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_state_records"+where, qargs...).Scan(&total); err != nil {
		return nil, err
	}
	limit := min(max(argInt(args, "limit", 50), 1), 100)
	offset := max(argInt(args, "offset", 0), 0)
	queryArgs := make([]any, 0, len(qargs)+3)
	queryArgs = append(queryArgs, workflowListFullDataBytes)
	queryArgs = append(queryArgs, qargs...)
	queryArgs = append(queryArgs, limit, offset)
	rows, err := s.db().QueryContext(ctx, `SELECT id, user_id, ledger_id, kind, revision, status,
		CASE WHEN length(CAST(data_json AS BLOB)) <= ? THEN data_json END,
		`+workflowListSummarySQL+`,
		length(CAST(data_json AS BLOB)) AS data_bytes,
		next_due_at, created_at, updated_at FROM mcp_state_records`+where+
		` ORDER BY created_at DESC, id ASC LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]any, 0)
	for rows.Next() {
		var (
			rec                store.MCPStateRecord
			small, summaryJSON sql.NullString
			dataBytes          int64
			nextDue            sql.NullString
			created, updated   string
		)
		if err := rows.Scan(&rec.ID, &rec.UserID, &rec.LedgerID, &rec.Kind, &rec.Revision, &rec.Status,
			&small, &summaryJSON, &dataBytes, &nextDue, &created, &updated); err != nil {
			return nil, err
		}
		if nextDue.Valid && nextDue.String != "" {
			parsed, _ := parseStoredTime(nextDue.String)
			rec.NextDueAt = &parsed
		}
		rec.CreatedAt, _ = parseStoredTime(created)
		rec.UpdatedAt, _ = parseStoredTime(updated)
		truncated := dataBytes > workflowListFullDataBytes
		rawData := small.String
		if truncated {
			rawData = summaryJSON.String
		}
		items = append(items, workflowListRecordOut(&rec, decodeJSONObject(rawData), dataBytes, truncated))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"items": items, "total": total}, nil
}

func workflowListRecordOut(rec *store.MCPStateRecord, data map[string]any, dataBytes int64, truncated bool) map[string]any {
	var nextDue any
	if rec.NextDueAt != nil {
		nextDue = formatISO(*rec.NextDueAt)
	}
	return map[string]any{
		"id":                 rec.ID,
		"ledger_internal_id": rec.LedgerID,
		"kind":               rec.Kind,
		"revision":           rec.Revision,
		"status":             rec.Status,
		"data":               data,
		"next_due_at":        nextDue,
		"created_at":         formatISO(rec.CreatedAt),
		"updated_at":         formatISO(rec.UpdatedAt),
		"data_bytes":         dataBytes,
		"data_truncated":     truncated,
	}
}

func scanStateRecord(scanner interface{ Scan(...any) error }) (*store.MCPStateRecord, error) {
	var (
		rec              store.MCPStateRecord
		nextDue          sql.NullString
		created, updated string
	)
	if err := scanner.Scan(&rec.ID, &rec.UserID, &rec.LedgerID, &rec.Kind, &rec.Revision, &rec.Status,
		&rec.DataJSON, &nextDue, &created, &updated); err != nil {
		return nil, err
	}
	if nextDue.Valid && nextDue.String != "" {
		parsed, _ := parseStoredTime(nextDue.String)
		rec.NextDueAt = &parsed
	}
	rec.CreatedAt, _ = parseStoredTime(created)
	rec.UpdatedAt, _ = parseStoredTime(updated)
	return &rec, nil
}

func (s *Service) toolGetWorkflowRecord(ctx context.Context, call *ToolCall) (any, error) {
	row, led, err := s.loadRecord(ctx, s.db(), call.Auth.UserID, argString(call.Arguments, "record_id"), "", false)
	if err != nil {
		return nil, err
	}
	out := recordOut(row, true)
	out["ledger_id"] = led.ExternalID
	return out, nil
}

func (s *Service) toolListTransactionSources(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	led, err := s.requireLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"), false, false)
	if err != nil {
		return nil, err
	}
	refs, err := s.opts.Store.ListMCPSourceReferencesByTx(ctx, led.ID, argString(args, "sync_id"))
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(refs))
	for i := range refs {
		out = append(out, sourceOut(&refs[i]))
	}
	return out, nil
}

func (s *Service) toolReconcileAccount(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	actual, _ := argFloat(args, "actual_balance")
	return s.reconcileAccount(ctx, call.Auth.UserID, argString(args, "ledger_id"), argString(args, "account_id"),
		argString(args, "at"), actual, argString(args, "time_zone"))
}

func (s *Service) reconcileAccount(ctx context.Context, userID, ledgerID, accountID, at string, actualBalance float64, timeZone string) (map[string]any, error) {
	if math.IsNaN(actualBalance) || math.IsInf(actualBalance, 0) {
		return nil, ValueError("actual_balance must be finite")
	}
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerID, false, true)
	if err != nil {
		return nil, err
	}
	owner := led.UserID
	all, err := s.visibleLedgers(ctx, s.db(), userID)
	if err != nil {
		return nil, err
	}
	ownerLedgers := make([]ledgerInfo, 0)
	ownerIDs := make([]string, 0)
	for _, l := range all {
		if l.UserID == owner {
			ownerLedgers = append(ownerLedgers, l)
			ownerIDs = append(ownerIDs, l.ID)
		}
	}
	cutoff, err := s.dateBoundary(at, true, timeZone)
	if err != nil {
		return nil, err
	}
	balances, err := s.accountBalances(ctx, userID, "", at, timeZone, "personal")
	if err != nil {
		return nil, err
	}
	var account map[string]any
	for _, raw := range balances["accounts"].([]any) {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if item["account_id"] == accountID && item["owner_user_id"] == owner {
			if account != nil {
				account = nil
				break
			}
			account = item
		}
	}
	if account == nil {
		return nil, ValueError("Account not found")
	}
	unassigned := make([]any, 0)
	if len(ownerIDs) > 0 {
		qargs := make([]any, 0, len(ownerIDs)+1)
		for _, id := range ownerIDs {
			qargs = append(qargs, id)
		}
		qargs = append(qargs, storeFormatTime(cutoff))
		rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+` FROM read_tx_projection
			WHERE ledger_id IN (`+placeholders(len(ownerIDs))+`)
			AND happened_at < ? AND tx_type IN ('income','expense') AND account_sync_id IS NULL
			ORDER BY happened_at DESC LIMIT 20`, qargs...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			unassigned = append(unassigned, serializeTx(row, row.CategoryName))
		}
	}
	rev, err := s.revision(ctx, s.db(), ownerIDs, owner)
	if err != nil {
		return nil, err
	}
	balance, _ := account["balance"].(float64)
	ledgerExternals := make([]any, 0, len(ownerLedgers))
	for _, l := range ownerLedgers {
		ledgerExternals = append(ledgerExternals, l.ExternalID)
	}
	tzOut := timeZone
	if tzOut == "" {
		tzOut = "Cloud default"
	}
	return map[string]any{
		"account":            account,
		"actual_balance":     actualBalance,
		"calculated_balance": balance,
		"difference":         actualBalance - balance,
		"reconciled":         math.Abs(actualBalance-balance) < 0.005,
		"at":                 at,
		"cutoff_exclusive":   formatISO(cutoff),
		"time_zone":          tzOut,
		"coverage": map[string]any{
			"ledger_ids": ledgerExternals, "revision": rev,
			"opening_balance_effective_date": "legacy opening balance has no effective date",
		},
		"unassigned_candidates": unassigned,
	}, nil
}

// ---------- workflow 写工具（6） ----------

func (s *Service) toolLinkTransactionSource(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	led, err := s.requireLedger(ctx, s.db(), userID, argString(args, "ledger_id"), true, false)
	if err != nil {
		return nil, err
	}
	sourceMap, _ := args["source"].(map[string]any)
	src := parseSourceInput(sourceMap)
	syncID := argString(args, "sync_id")
	var out map[string]any
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		result, err := s.linkSource(ctx, tx, userID, led, syncID, src, "")
		if err != nil {
			return err
		}
		out = result
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			return nil, ValueError("SOURCE_CONFLICT: source was linked concurrently; read it before retrying")
		}
		return nil, err
	}
	return out, nil
}

func (s *Service) toolUnlinkTransactionSource(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	if !argBool(args, "confirm", false) {
		return map[string]any{"status": "confirmation_required"}, nil
	}
	led, err := s.requireLedger(ctx, s.db(), userID, argString(args, "ledger_id"), true, false)
	if err != nil {
		return nil, err
	}
	ref, err := s.opts.Store.GetMCPSourceReference(ctx, argString(args, "reference_id"))
	if err != nil {
		return nil, err
	}
	if ref == nil || ref.LedgerID != led.ID {
		return nil, ValueError("Source reference not found")
	}
	meta := decodeJSONObject(ref.MetadataJSON)
	if reserved, _ := meta["_reserved"].(bool); reserved {
		return nil, ValueError("Source belongs to an unfinished import; resume that operation first")
	}
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		uid := userID
		lid := led.ID
		if err := store.InsertAuditLogTx(ctx, tx, &uid, &lid, "mcp_source_unlink",
			map[string]any{"reference_id": ref.ID, "before": sourceOut(ref)}, s.nowUTC()); err != nil {
			return err
		}
		_, err := store.DeleteMCPSourceReferenceTx(ctx, tx, led.ID, ref.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "unlinked", "reference_id": ref.ID}, nil
}

func (s *Service) toolPreviewImport(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	rawList, _ := args["candidates"].([]any)
	candidates := make([]map[string]any, 0, len(rawList))
	for _, raw := range rawList {
		if m, ok := raw.(map[string]any); ok {
			candidates = append(candidates, m)
		}
	}
	var expected *int64
	if v, ok := args["expected_revision"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			expected = &n
		}
	}
	return s.previewImport(ctx, call.Auth.UserID, argString(args, "ledger_id"), candidates,
		argString(args, "time_zone"), argString(args, "plan_id"), expected)
}

func cloneMapJSON(m map[string]any) map[string]any {
	raw, err := pyjson.Marshal(m, pyjson.DefaultOptions())
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := pyjson.DecodeUseNumber(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func (s *Service) previewImport(ctx context.Context, userID, ledgerID string, candidates []map[string]any, timeZone, planID string, expectedRevision *int64) (map[string]any, error) {
	if len(candidates) < 1 || len(candidates) > 200 {
		return nil, ValueError("Import previews accept 1..200 candidates; split larger source files into plans")
	}
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerID, true, false)
	if err != nil {
		return nil, err
	}
	baseRevision, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	preview := make([]any, 0, len(candidates))
	errorsList := make([]any, 0)
	seenSources := map[string]bool{}
	balanceEffects := map[string]float64{}
	for index, candidate := range candidates {
		item := cloneMapJSON(candidate)
		if v, ok := item["sources"]; !ok || v == nil {
			item["sources"] = []any{}
		}
		action := stringArg(candidate, "action")
		if action == "" {
			action = "create"
		}
		item["index"] = index
		status := "ready"
		if action == "skip" {
			status = "skip"
		}
		item["status"] = status
		item["similar"] = []any{}
		if action == "skip" {
			preview = append(preview, item)
			continue
		}
		rawSources, _ := candidate["sources"].([]any)
		sources := make([]sourceInput, 0, len(rawSources))
		for _, raw := range rawSources {
			if m, ok := raw.(map[string]any); ok {
				sources = append(sources, parseSourceInput(m))
			}
		}
		known := make([]string, 0)
		for _, src := range sources {
			identity := src.SourceSystem + "\x00" + src.SourceID
			if seenSources[identity] {
				errorsList = append(errorsList, map[string]any{"index": index, "code": "DUPLICATE_SOURCE_IN_PLAN"})
			}
			seenSources[identity] = true
			ref, err := s.findSourceRef(ctx, s.db(), led.ID, src.SourceSystem, src.SourceID)
			if err != nil {
				return nil, err
			}
			if ref != nil {
				known = append(known, ref.TxSyncID)
			}
		}
		if len(known) > 0 {
			unique := map[string]bool{}
			for _, id := range known {
				unique[id] = true
			}
			existingSync := stringArg(candidate, "existing_sync_id")
			if len(unique) != 1 || (existingSync != "" && existingSync != known[0]) {
				errorsList = append(errorsList, map[string]any{"index": index, "code": "SOURCE_CONFLICT"})
			} else {
				exists, err := s.txExists(ctx, s.db(), led.ID, known[0])
				if err != nil {
					return nil, err
				}
				if !exists {
					errorsList = append(errorsList, map[string]any{"index": index, "code": "SOURCE_TARGET_DELETED"})
				} else {
					item["status"] = "existing"
					item["existing_sync_id"] = known[0]
				}
			}
		}
		if action == "link" {
			existingSync := stringArg(candidate, "existing_sync_id")
			exists := false
			if existingSync != "" {
				exists, err = s.txExists(ctx, s.db(), led.ID, existingSync)
				if err != nil {
					return nil, err
				}
			}
			if !exists {
				errorsList = append(errorsList, map[string]any{"index": index, "code": "LINK_TARGET_NOT_FOUND"})
			} else {
				item["status"] = "link"
				item["existing_sync_id"] = existingSync
			}
		}
		txRaw, _ := candidate["transaction"].(map[string]any)
		validated, verr := validateBatchItem(txRaw)
		var body map[string]any
		if verr == nil {
			body, verr = s.prepareTransaction(ctx, userID, led, validated, timeZone, nil, true)
		}
		if verr != nil {
			item["status"] = "invalid"
			errorsList = append(errorsList, map[string]any{"index": index, "code": "INVALID_TRANSACTION", "message": verr.Error()})
		} else {
			item["normalized"] = body
			if item["status"] == "ready" {
				stampText, _ := body["happened_at"].(string)
				stamp, perr := parseStoredTime(stampText)
				if perr == nil {
					qargs := []any{led.ID, body["tx_type"], body["amount"],
						storeFormatTime(stamp.Add(-24 * time.Hour)), storeFormatTime(stamp.Add(24 * time.Hour))}
					rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+` FROM read_tx_projection
						WHERE ledger_id = ? AND tx_type = ? AND amount = ?
						AND happened_at >= ? AND happened_at <= ? LIMIT 10`, qargs...)
					if err != nil {
						return nil, err
					}
					similar := make([]any, 0, len(rows))
					for _, row := range rows {
						similar = append(similar, serializeTx(row, row.CategoryName))
					}
					item["similar"] = similar
					allowSimilar := argBool(candidate, "allow_similar", false)
					if len(similar) > 0 && !allowSimilar {
						item["status"] = "review_required"
					}
				}
				amount, _ := body["amount"].(float64)
				txType, _ := body["tx_type"].(string)
				type effect struct {
					id    string
					delta float64
				}
				var effects []effect
				if txType == "transfer" {
					fromID, _ := body["from_account_id"].(string)
					toID, _ := body["to_account_id"].(string)
					effects = []effect{{fromID, -amount}, {toID, amount}}
				} else {
					accountID, _ := body["account_id"].(string)
					delta := -amount
					if txType == "income" {
						delta = amount
					}
					effects = []effect{{accountID, delta}}
				}
				for _, eff := range effects {
					if eff.id != "" {
						balanceEffects[eff.id] += eff.delta
					}
				}
			}
		}
		preview = append(preview, item)
	}
	after, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	if after != baseRevision {
		return nil, ValueError("REVISION_CONFLICT: data changed during preview; retry preview")
	}
	ready := len(errorsList) == 0
	if ready {
		for _, raw := range preview {
			if item, ok := raw.(map[string]any); ok && item["status"] == "review_required" {
				ready = false
				break
			}
		}
	}
	effectsOut := map[string]any{}
	for k, v := range balanceEffects {
		effectsOut[k] = v
	}
	data := map[string]any{
		"base_revision": baseRevision, "items": preview, "errors": errorsList,
		"balance_effects": effectsOut, "time_zone": nilIfEmpty(timeZone), "ready": ready,
	}
	status := "needs_review"
	if ready {
		status = "ready"
	}
	return s.saveRecord(ctx, userID, led, saveRecordOptions{
		kind: "import_plan", data: data, recordID: planID, expectedRevision: expectedRevision, status: status,
	})
}

func (s *Service) toolExecuteImportPlan(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	expected, _ := jsonInt(args["expected_revision"])
	return s.executeImportPlan(ctx, call.Auth.UserID, argString(args, "plan_id"), expected, argBool(args, "confirm", false))
}

func (s *Service) executeImportPlan(ctx context.Context, userID, planID string, expectedRevision int64, confirm bool) (map[string]any, error) {
	if !confirm {
		return map[string]any{"status": "confirmation_required", "plan_id": planID}, nil
	}
	row, ledger, err := s.loadRecord(ctx, s.db(), userID, planID, "import_plan", true)
	if err != nil {
		return nil, err
	}
	if row.UserID != userID {
		return nil, ValueError("Only the preview creator can execute its import operation")
	}
	if row.Revision != expectedRevision {
		return nil, ValueError("REVISION_CONFLICT: import plan version changed")
	}
	data := decodeJSONObject(row.DataJSON)
	readyFlag, _ := data["ready"].(bool)
	if !readyFlag {
		return nil, ValueError("Import plan contains unresolved errors or similar transactions")
	}
	if row.Status == "undone" {
		return nil, ValueError("Import plan was undone; create a new preview")
	}
	request := map[string]any{"plan_id": planID, "plan_revision": expectedRevision}
	operation, err := s.findOperation(ctx, userID, "import:"+planID, request, "import", ledger.ID)
	if err != nil {
		return nil, err
	}
	if operation == nil {
		currentRev, err := s.revision(ctx, s.db(), []string{ledger.ID}, ledger.UserID)
		if err != nil {
			return nil, err
		}
		baseRev, _ := jsonInt(data["base_revision"])
		if currentRev != baseRev {
			return nil, ValueError("REVISION_CONFLICT: ledger changed after preview; refresh the plan")
		}
	}
	items, _ := data["items"].([]any)
	// Reserve source identities before any transaction writes.
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		for _, rawItem := range items {
			item, _ := rawItem.(map[string]any)
			if item == nil || item["status"] == "skip" {
				continue
			}
			rawSources, _ := item["sources"].([]any)
			existingSync := stringArg(item, "existing_sync_id")
			for _, rawSource := range rawSources {
				m, _ := rawSource.(map[string]any)
				src := parseSourceInput(m)
				ref, err := s.findSourceRef(ctx, tx, ledger.ID, src.SourceSystem, src.SourceID)
				if err != nil {
					return err
				}
				if ref != nil {
					meta := decodeJSONObject(ref.MetadataJSON)
					sameReservation := false
					if plan, _ := meta["import_plan_id"].(string); plan == planID {
						sameReservation = true
					}
					sameTarget := existingSync != "" && existingSync == ref.TxSyncID
					if !sameReservation && !sameTarget {
						return ValueError("SOURCE_CONFLICT: external identity changed after preview")
					}
					continue
				}
				if item["status"] == "ready" {
					index, _ := jsonInt(item["index"])
					if err := s.reserveSource(ctx, tx, userID, ledger, planID, int(index), src); err != nil {
						return err
					}
				} else if existingSync != "" {
					if _, err := s.linkSource(ctx, tx, userID, ledger, existingSync, src, ""); err != nil {
						return err
					}
				}
			}
		}
		now := s.nowUTC()
		res, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET status = 'executing', updated_at = ?
			WHERE id = ? AND revision = ?`, store.FormatTime(now), planID, expectedRevision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ValueError("REVISION_CONFLICT: import plan version changed")
		}
		return nil
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			return nil, ValueError("SOURCE_CONFLICT: another import reserved this source; refresh preview")
		}
		return nil, err
	}
	creates := make([]map[string]any, 0)
	for _, rawItem := range items {
		if item, ok := rawItem.(map[string]any); ok && item["status"] == "ready" {
			creates = append(creates, item)
		}
	}
	bodies := make([]any, 0, len(creates))
	for _, item := range creates {
		normalized, _ := item["normalized"].(map[string]any)
		body := make(map[string]any, len(normalized))
		for k, v := range normalized {
			if k != "base_change_id" {
				body[k] = v
			}
		}
		bodies = append(bodies, body)
	}
	path := s.apiPrefix() + "/write/ledgers/" + ledger.ExternalID + "/transactions/batch"
	steps := make([]writeStep, 0)
	for start := 0; start < len(bodies); start += batchChunkSize {
		end := min(start+batchChunkSize, len(bodies))
		steps = append(steps, writeStep{
			Method: "POST", Path: path,
			Body: map[string]any{
				"base_change_id": int64(0), "auto_ai_tag": false, "transactions": bodies[start:end],
				"extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
			},
		})
	}
	outcome, err := s.runWrite(ctx, userID, ledger, "import", request, steps, "import:"+planID)
	if err != nil {
		return nil, err
	}
	if outcome["status"] != "completed" {
		return outcome, nil
	}
	syncIDs := sliceFromAny(outcome["sync_ids"])
	if len(syncIDs) != len(creates) {
		return nil, ValueError("Operation results do not match import plan")
	}
	createdMap := map[int]string{}
	for i, item := range creates {
		index, _ := jsonInt(item["index"])
		id, _ := syncIDs[i].(string)
		createdMap[int(index)] = id
	}
	createdRevisions := map[string]any{}
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		current, _, err := s.loadRecord(ctx, tx, userID, planID, "import_plan", true)
		if err != nil {
			return err
		}
		if current.Revision != expectedRevision {
			return ValueError("REVISION_CONFLICT: plan changed while executing; operation is retained")
		}
		for _, rawItem := range items {
			item, _ := rawItem.(map[string]any)
			if item == nil || item["status"] == "skip" {
				continue
			}
			index, _ := jsonInt(item["index"])
			syncID := createdMap[int(index)]
			if syncID == "" {
				syncID = stringArg(item, "existing_sync_id")
			}
			if syncID == "" {
				continue
			}
			rawSources, _ := item["sources"].([]any)
			for _, rawSource := range rawSources {
				m, _ := rawSource.(map[string]any)
				src := parseSourceInput(m)
				if _, err := s.linkSource(ctx, tx, userID, ledger, syncID, src, planID); err != nil {
					return err
				}
			}
			if _, created := createdMap[int(index)]; created {
				var minChange sql.NullInt64
				if err := tx.QueryRowContext(ctx, `SELECT MIN(seq) FROM change_log WHERE ledger_id = ?
					AND entity_type = 'transaction' AND entity_sync_id = ? AND action = 'upsert'`,
					ledger.ID, syncID).Scan(&minChange); err != nil {
					return err
				}
				createdRevisions[syncID] = minChange.Int64
			}
		}
		updatedData := cloneMapJSON(data)
		updatedData["operation_id"] = outcome["operation_id"]
		updatedData["created_revisions"] = createdRevisions
		now := s.nowUTC()
		res, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET data_json = ?, status = 'completed', updated_at = ?
			WHERE id = ? AND revision = ?`, encodeJSON(updatedData), store.FormatTime(now), planID, expectedRevision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ValueError("REVISION_CONFLICT: plan changed while executing; operation is retained")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := map[string]any{}
	maps.Copy(result, outcome)
	result["plan_id"] = planID
	result["plan_revision"] = expectedRevision
	result["sources_linked"] = true
	return result, nil
}

func (s *Service) toolUndoImportPlan(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	expected, _ := jsonInt(args["expected_revision"])
	return s.undoImportPlan(ctx, call.Auth.UserID, argString(args, "plan_id"), expected, argBool(args, "confirm", false))
}

func (s *Service) undoImportPlan(ctx context.Context, userID, planID string, expectedRevision int64, confirm bool) (map[string]any, error) {
	if !confirm {
		return map[string]any{"status": "confirmation_required"}, nil
	}
	row, ledger, err := s.loadRecord(ctx, s.db(), userID, planID, "import_plan", true)
	if err != nil {
		return nil, err
	}
	if row.UserID != userID {
		return nil, ValueError("Only the import creator can undo its operation")
	}
	if row.Revision != expectedRevision || (row.Status != "completed" && row.Status != "undone") {
		return nil, ValueError("Plan version/status does not permit undo")
	}
	data := decodeJSONObject(row.DataJSON)
	if row.Status == "undone" {
		return map[string]any{"status": "undone", "plan_id": planID}, nil
	}
	createdRevisions, _ := data["created_revisions"].(map[string]any)
	conflicts := make([]any, 0)
	steps := make([]writeStep, 0)
	for syncID, rawExpected := range createdRevisions {
		expected, _ := jsonInt(rawExpected)
		rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?", ledger.ID, syncID)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			continue
		}
		if rows[0].SourceChangeID != expected {
			conflicts = append(conflicts, syncID)
		}
		steps = append(steps, writeStep{
			Method: "DELETE",
			Path:   s.apiPrefix() + "/write/ledgers/" + ledger.ExternalID + "/transactions/" + syncID,
			Body:   map[string]any{"base_change_id": int64(0), "expected_revision": expected},
		})
	}
	if len(conflicts) > 0 {
		return map[string]any{"status": "conflict", "modified_sync_ids": conflicts, "deleted_count": 0}, nil
	}
	outcome, err := s.runWrite(ctx, userID, ledger, "undo_import",
		map[string]any{"plan_id": planID, "revision": expectedRevision}, steps, "undo:"+planID)
	if err != nil {
		return nil, err
	}
	if outcome["status"] == "completed" {
		err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
			now := s.nowUTC()
			if _, err := tx.ExecContext(ctx, `UPDATE mcp_state_records SET status = 'undone', updated_at = ?
				WHERE id = ? AND revision = ?`, store.FormatTime(now), planID, expectedRevision); err != nil {
				return err
			}
			for syncID := range createdRevisions {
				if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_source_references WHERE ledger_id = ? AND tx_sync_id = ?`,
					ledger.ID, syncID); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	result := map[string]any{}
	maps.Copy(result, outcome)
	result["plan_id"] = planID
	return result, nil
}

func (s *Service) toolSaveReconciliationCheckpoint(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	if !argBool(args, "confirm", false) {
		return map[string]any{"status": "confirmation_required"}, nil
	}
	ledgerID := argString(args, "ledger_id")
	at := argString(args, "at")
	timeZone := argString(args, "time_zone")
	actual, _ := argFloat(args, "actual_balance")
	result, err := s.reconcileAccount(ctx, userID, ledgerID, argString(args, "account_id"), at, actual, timeZone)
	if err != nil {
		return nil, err
	}
	coverageFrom := argString(args, "coverage_from")
	if coverageFrom != "" {
		from, err := s.dateBoundary(coverageFrom, false, timeZone)
		if err != nil {
			return nil, err
		}
		end, err := s.dateBoundary(at, true, timeZone)
		if err != nil {
			return nil, err
		}
		if !from.Before(end) {
			return nil, ValueError("coverage_from must precede the checkpoint end")
		}
	}
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerID, false, true)
	if err != nil {
		return nil, err
	}
	data := map[string]any{}
	maps.Copy(data, result)
	data["source_system"] = argString(args, "source_system")
	data["coverage_from"] = nilIfEmpty(coverageFrom)
	data["confirmed_by_user_id"] = userID
	return s.saveRecord(ctx, userID, led, saveRecordOptions{kind: "checkpoint", data: data, status: "confirmed"})
}

var _ = errors.Is
var _ = fmt.Sprint
