package mcp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

// MCPRequestError 对齐上游 write_tools.MCPRequestError：内部写路径失败的安全错误。
type MCPRequestError struct {
	StatusCode int
	ErrorCode  string
	Message    string
}

func (e *MCPRequestError) Error() string { return e.Message }

func newMCPRequestError(status int, message string) *MCPRequestError {
	message = truncateRunes(message, 300)
	code := fmt.Sprintf("HTTP_%d", status)
	if strings.Contains(message, "REVISION_CONFLICT") {
		code = "REVISION_CONFLICT"
	}
	return &MCPRequestError{StatusCode: status, ErrorCode: code, Message: message}
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (8 * i))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

func (s *Service) apiPrefix() string {
	if s.opts.Config != nil {
		return s.opts.Config.APIPrefixOrDefault()
	}
	return "/api/v1"
}

// mapFromAny 把结构体/任意值转成 JSON 对象 map。
func mapFromAny(v any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	raw, err := pyjson.Marshal(v, pyjson.DefaultOptions())
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := pyjson.DecodeUseNumber(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func jsonNormalizedMap(v any) map[string]any {
	raw, err := pyjson.Marshal(v, pyjson.DefaultOptions())
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := pyjson.DecodeUseNumber(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func sliceFromAny(v any) []any {
	if v == nil {
		return []any{}
	}
	if list, ok := v.([]any); ok {
		return list
	}
	raw, err := pyjson.Marshal(v, pyjson.DefaultOptions())
	if err != nil {
		return []any{}
	}
	var out []any
	if err := pyjson.DecodeUseNumber(raw, &out); err != nil {
		return []any{}
	}
	return out
}

// writeStep 是一次 MCP 内部写调用（对应上游 _self_call 的 method/path/body/headers）。
type writeStep struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Body    map[string]any    `json:"body"`
	Headers map[string]string `json:"headers,omitempty"`
}

func stepFromMap(m map[string]any) writeStep {
	step := writeStep{}
	if v, ok := m["method"].(string); ok {
		step.Method = v
	}
	if v, ok := m["path"].(string); ok {
		step.Path = v
	}
	if v, ok := m["body"].(map[string]any); ok {
		step.Body = v
	}
	return step
}

func (s *Service) mapWriteError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*MCPRequestError](err); ok {
		return apiErr
	}
	if batchErr, ok := errors.AsType[*write.BatchItemError](err); ok {
		return newMCPRequestError(400, batchErr.Error())
	}
	if validationErr, ok := errors.AsType[*write.ValidationError](err); ok {
		return newMCPRequestError(400, validationErr.Message)
	}
	if notFound, ok := errors.AsType[*write.NotFoundError](err); ok {
		return newMCPRequestError(404, notFound.Error())
	}
	if conflict, ok := errors.AsType[*write.ConflictError](err); ok {
		return newMCPRequestError(409, conflict.Message)
	}
	if revision, ok := errors.AsType[*write.RevisionConflictError](err); ok {
		return newMCPRequestError(409, revision.Error())
	}
	if _, ok := errors.AsType[*write.WriteConflictError](err); ok {
		return newMCPRequestError(409, "Write conflict")
	}
	switch {
	case errors.Is(err, write.ErrIdempotencyReused):
		return newMCPRequestError(409, err.Error())
	case errors.Is(err, write.ErrLedgerNotFound):
		return newMCPRequestError(404, "Ledger not found")
	case errors.Is(err, write.ErrForbidden):
		return newMCPRequestError(403, "write role forbidden")
	case errors.Is(err, write.ErrEntityNotFound):
		return newMCPRequestError(404, "Entity not found")
	case errors.Is(err, write.ErrWriteConflict):
		return newMCPRequestError(409, "Write conflict")
	}
	if s.logger != nil {
		s.logger.Error("mcp: internal write failed", "error", err)
	}
	return newMCPRequestError(503, "Internal server error")
}

// callWriteStep 进程内执行一步写操作（对齐上游 _self_call 到 /write/* 端点）。
func (s *Service) callWriteStep(ctx context.Context, userID string, step writeStep) (map[string]any, error) {
	engine := s.opts.WriteEngine
	if engine == nil {
		return nil, newMCPRequestError(503, "write engine is not configured")
	}
	prefix := strings.TrimRight(s.apiPrefix(), "/")
	path := step.Path
	if after, ok := strings.CutPrefix(path, prefix); ok {
		path = after
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 || parts[0] != "write" || parts[1] != "ledgers" {
		return nil, newMCPRequestError(404, "Request rejected")
	}
	body := step.Body
	if body == nil {
		body = map[string]any{}
	}
	method := strings.ToUpper(step.Method)
	idemKey := ""
	if step.Headers != nil {
		idemKey = step.Headers["Idempotency-Key"]
	}
	scope := write.Scope{
		UserID:             userID,
		DeviceID:           "mcp-internal",
		IdempotencyKey:     idemKey,
		Method:             method,
		Path:               step.Path,
		FingerprintPayload: body,
	}
	if v, ok := body["base_change_id"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			scope.BaseChangeID = n
		}
	}
	ledgerExternal := ""
	if len(parts) >= 3 {
		ledgerExternal = parts[2]
	}
	scope.LedgerExternalID = ledgerExternal
	ownerRoles := []string{"owner"}
	txRoles := []string{"owner", "editor"}

	var (
		out           any
		entity        string
		action        string
		meta          *write.CommitMeta
		err           error
		ledgerExt     = ledgerExternal
		formerMembers []string
	)
	if len(parts) == 2 && method == "POST" {
		// 处理 POST /write/ledgers
		meta, err = engine.CreateLedger(ctx, scope, body)
		entity, action = "ledger", "upsert"
		if err == nil {
			ledgerExt = meta.LedgerID
		}
		out = meta
	} else if len(parts) == 3 {
		switch method {
		case "PATCH":
			scope.RequiredRoles = ownerRoles
			meta, err = engine.UpdateLedgerMeta(ctx, scope, body)
			entity, action = "ledger", "upsert"
			out = meta
		case "DELETE":
			scope.RequiredRoles = ownerRoles
			scope.BaseChangeID = 0
			scope.IdempotencyKey = ""
			if engine != nil {
				formerMembers, _ = engine.LedgerMemberUserIDs(ctx, userID, ledgerExternal)
			}
			meta, err = engine.DeleteLedger(ctx, scope)
			entity, action = "ledger", "delete"
			out = meta
		default:
			err = newMCPRequestError(405, "Method Not Allowed")
		}
	} else if len(parts) >= 4 {
		entityName := parts[3]
		rest := parts[4:]
		switch entityName {
		case "meta":
			if method != "PATCH" {
				err = newMCPRequestError(405, "Method Not Allowed")
				break
			}
			scope.RequiredRoles = ownerRoles
			meta, err = engine.UpdateLedgerMeta(ctx, scope, body)
			entity, action = "ledger", "upsert"
			out = meta
		case "transactions":
			if len(rest) == 0 && method == "POST" {
				scope.RequiredRoles = txRoles
				meta, err = engine.CreateTransaction(ctx, scope, body)
				entity, action = "transaction", "upsert"
				out = meta
			} else if len(rest) == 1 && rest[0] == "batch" && method == "POST" {
				scope.RequiredRoles = txRoles
				if _, ok := body["auto_ai_tag"]; !ok {
					body["auto_ai_tag"] = false
				}
				if _, ok := body["extra_tag_name"]; !ok {
					body["extra_tag_name"] = nil
				}
				if _, ok := body["attach_image_id"]; !ok {
					body["attach_image_id"] = nil
				}
				if _, ok := body["locale"]; !ok {
					body["locale"] = "zh"
				}
				if _, ok := body["base_change_id"]; !ok {
					body["base_change_id"] = 0
				}
				var res *write.BatchCreateResult
				res, err = engine.BatchCreateTransactions(ctx, scope, body)
				entity, action = "transaction", "upsert"
				out = res
			} else if len(rest) == 1 && method == "PATCH" {
				scope.RequiredRoles = txRoles
				meta, err = engine.UpdateTransaction(ctx, scope, rest[0], body)
				entity, action = "transaction", "upsert"
				out = meta
			} else if len(rest) == 1 && method == "DELETE" {
				scope.RequiredRoles = txRoles
				meta, err = engine.DeleteTransaction(ctx, scope, rest[0], body)
				entity, action = "transaction", "delete"
				out = meta
			} else {
				err = newMCPRequestError(404, "Request rejected")
			}
		case "accounts", "categories", "tags", "budgets":
			scope.RequiredRoles = ownerRoles
			switch entityName {
			case "accounts":
				entity = "account"
			case "categories":
				entity = "category"
			case "tags":
				entity = "tag"
			case "budgets":
				entity = "budget"
			}
			if len(rest) == 0 && method == "POST" {
				switch entity {
				case "account":
					meta, err = engine.CreateAccount(ctx, scope, body)
				case "category":
					meta, err = engine.CreateCategory(ctx, scope, body)
				case "tag":
					meta, err = engine.CreateTag(ctx, scope, body)
				case "budget":
					meta, err = engine.CreateBudget(ctx, scope, body)
				}
				action = "upsert"
			} else if len(rest) == 1 && method == "PATCH" {
				switch entity {
				case "account":
					meta, err = engine.UpdateAccount(ctx, scope, rest[0], body)
				case "category":
					meta, err = engine.UpdateCategory(ctx, scope, rest[0], body)
				case "tag":
					meta, err = engine.UpdateTag(ctx, scope, rest[0], body)
				case "budget":
					meta, err = engine.UpdateBudget(ctx, scope, rest[0], body)
				}
				action = "upsert"
			} else if len(rest) == 1 && method == "DELETE" {
				switch entity {
				case "account":
					meta, err = engine.DeleteAccount(ctx, scope, rest[0])
				case "category":
					meta, err = engine.DeleteCategory(ctx, scope, rest[0])
				case "tag":
					meta, err = engine.DeleteTag(ctx, scope, rest[0])
				case "budget":
					meta, err = engine.DeleteBudget(ctx, scope, rest[0])
				}
				action = "delete"
			} else {
				err = newMCPRequestError(404, "Request rejected")
			}
			out = meta
		default:
			err = newMCPRequestError(404, "Request rejected")
		}
	}
	if err != nil {
		return nil, s.mapWriteError(err)
	}
	result := mapFromAny(out)
	if meta != nil {
		s.afterWrite(ctx, userID, ledgerExt, meta, entity, action, formerMembers)
	}
	return result, nil
}

// afterWrite 对齐 routers.Write.afterCommit：账本 WS 广播 + 共享字典资源广播。
func (s *Service) afterWrite(ctx context.Context, userID, ledgerExternal string, meta *write.CommitMeta, entity, action string, formerMembers []string) {
	if meta == nil || meta.IdempotencyReplayed || s.opts.Broadcast == nil {
		return
	}
	if entity == "ledger" && action == "delete" {
		// 与 routers.Write.deleteLedger 一致：sync_change 只发 owner，member_change 发给
		// owner ∪ 删除前成员（DeleteLedger 之后 ledger_members 只剩 owner）。
		s.opts.Broadcast(userID, map[string]any{
			"type":            "sync_change",
			"ledgerId":        meta.LedgerID,
			"serverCursor":    meta.NewChangeID,
			"serverTimestamp": meta.ServerTimestamp,
		})
		targets := map[string]bool{userID: true}
		for _, id := range formerMembers {
			if id != "" {
				targets[id] = true
			}
		}
		for target := range targets {
			s.opts.Broadcast(target, map[string]any{
				"type":       "member_change",
				"ledgerId":   meta.LedgerID,
				"changeType": "removed",
				"userId":     target,
				"reason":     "ledger_deleted",
			})
		}
		return
	}
	if meta.NewChangeID != 0 && ledgerExternal != "" {
		members := []string{userID}
		if s.opts.WriteEngine != nil {
			if ids, err := s.opts.WriteEngine.LedgerMemberUserIDs(ctx, userID, ledgerExternal); err == nil && len(ids) > 0 {
				members = ids
			}
		}
		for _, member := range members {
			s.opts.Broadcast(member, map[string]any{
				"type":            "sync_change",
				"ledgerId":        ledgerExternal,
				"serverCursor":    meta.NewChangeID,
				"serverTimestamp": meta.ServerTimestamp,
			})
		}
	}
	if (entity == "account" || entity == "category" || entity == "tag") && s.opts.WriteEngine != nil {
		syncID := ""
		if meta.EntityID != nil {
			syncID = *meta.EntityID
		}
		if syncID == "" {
			return
		}
		recipients, err := s.opts.WriteEngine.SharedResourceRecipients(ctx, userID)
		if err != nil || len(recipients) == 0 {
			return
		}
		payload := map[string]any{"syncId": syncID}
		if action == "upsert" {
			if row, err := s.opts.WriteEngine.UserEntityPayload(ctx, userID, entity, syncID); err == nil && row != nil {
				payload = make(map[string]any, len(row)+1)
				for k, v := range row {
					if v != nil {
						payload[k] = v
					}
				}
				payload["syncId"] = syncID
			}
		}
		if entity == "account" && action != "delete" {
			payload["initialBalance"] = 0.0
		}
		for _, recipient := range recipients {
			s.opts.Broadcast(recipient.UserID, map[string]any{
				"type":         "shared_resource_change",
				"ledgerId":     recipient.LedgerExternalID,
				"resourceType": entity,
				"action":       action,
				"payload":      payload,
			})
		}
	}
}

// operationOut 对齐上游 operations.operation_out。
func operationOut(row *storeMCPWriteOperation) map[string]any {
	results := decodeJSONArray(row.ResultsJSON)
	plan := decodeJSONArray(row.PlanJSON)
	syncIDs := make([]any, 0)
	for _, raw := range results {
		result, _ := raw.(map[string]any)
		if result == nil {
			continue
		}
		if ids, ok := result["created_sync_ids"].([]any); ok {
			syncIDs = append(syncIDs, ids...)
			continue
		}
		if id, ok := result["entity_id"].(string); ok && id != "" {
			syncIDs = append(syncIDs, id)
		}
	}
	var errObj any
	if row.ErrorJSON != nil && strings.TrimSpace(*row.ErrorJSON) != "" {
		var parsed any
		if pyjson.DecodeUseNumber([]byte(*row.ErrorJSON), &parsed) == nil {
			errObj = parsed
		}
	}
	return map[string]any{
		"operation_id":         row.ID,
		"status":               row.Status,
		"kind":                 row.Kind,
		"completed_steps":      len(results),
		"total_steps":          len(plan),
		"transaction_boundary": "Each step commits independently; completed steps are retained on failure",
		"sync_ids":             syncIDs,
		"results":              results,
		"error":                errObj,
	}
}

// storeMCPWriteOperation 是 store.MCPWriteOperation 的别名（避免本文件到处写长包名）。
type storeMCPWriteOperation = store.MCPWriteOperation

func decodeJSONArray(raw string) []any {
	if strings.TrimSpace(raw) == "" {
		return []any{}
	}
	var out []any
	if err := pyjson.DecodeUseNumber([]byte(raw), &out); err != nil {
		return []any{}
	}
	if out == nil {
		return []any{}
	}
	return out
}

// findOperation 对齐上游 operations.find_operation。
func (s *Service) findOperation(ctx context.Context, userID, key string, request any, kind, ledgerID string) (*storeMCPWriteOperation, error) {
	row, err := s.opts.Store.GetMCPWriteOperationByKey(ctx, userID, key)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	if row.RequestHash != fingerprint(request) || (kind != "" && row.Kind != kind) || (ledgerID != "" && row.LedgerID != ledgerID) {
		return nil, ValueError("IDEMPOTENCY_CONFLICT: key was already used with different arguments")
	}
	return row, nil
}

// saveOperation 对齐上游 operations.save_operation（幂等插入 + 冲突比较）。
func (s *Service) saveOperation(ctx context.Context, userID, ledgerID, key, kind string, request any, steps []writeStep) (*storeMCPWriteOperation, error) {
	existing, err := s.findOperation(ctx, userID, key, request, kind, ledgerID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	planRaw, err := pyjson.Dumps(steps)
	if err != nil {
		return nil, err
	}
	now := s.nowUTC()
	op := &storeMCPWriteOperation{
		ID: newUUID(), UserID: userID, LedgerID: ledgerID, RequestKey: key, RequestHash: fingerprint(request),
		Kind: kind, Status: "pending", PlanJSON: string(planRaw), ResultsJSON: "[]",
		CreatedAt: now, UpdatedAt: now,
	}
	var stored *storeMCPWriteOperation
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		row, inserted, err := store.InsertMCPWriteOperationIfAbsentTx(ctx, tx, op)
		if err != nil {
			return err
		}
		stored = row
		_ = inserted
		return nil
	})
	if err != nil {
		return nil, err
	}
	if stored.RequestHash != fingerprint(request) || stored.Kind != kind || stored.LedgerID != ledgerID {
		return nil, ValueError("IDEMPOTENCY_CONFLICT: key was already used with different arguments")
	}
	return stored, nil
}

// executeOperation 对齐上游 operations.execute_operation：短租约防并发，逐步追加结果。
func (s *Service) executeOperation(ctx context.Context, row *storeMCPWriteOperation, userID string) (map[string]any, error) {
	now := s.nowUTC()
	lease := newUUID()
	leaseUntil := now.Add(5 * time.Minute)
	acquired := false
	err := s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		ok, err := store.AcquireMCPWriteOperationLeaseTx(ctx, tx, row.ID, lease, leaseUntil, now)
		if err != nil || !ok {
			return err
		}
		acquired = true
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_write_operations SET status = 'running', updated_at = ? WHERE id = ? AND lease_id = ?`,
			store.FormatTime(now), row.ID, lease); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	current, err := s.opts.Store.GetMCPWriteOperation(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, ValueError("Operation not found")
	}
	if !acquired {
		return operationOut(current), nil
	}
	steps := decodeJSONArray(current.PlanJSON)
	results := decodeJSONArray(current.ResultsJSON)
	status := "completed"
	var errObj any
	for index := len(results); index < len(steps); index++ {
		stepMap, _ := steps[index].(map[string]any)
		step := stepFromMap(stepMap)
		step.Headers = map[string]string{"Idempotency-Key": fmt.Sprintf("mcp:%s:%d", current.ID, index)}
		result, callErr := s.callWriteStep(ctx, userID, step)
		if callErr != nil {
			if len(results) > 0 {
				status = "partial"
			} else {
				status = "failed"
			}
			statusCode := 503
			var code string
			if reqErr, ok := errors.AsType[*MCPRequestError](callErr); ok {
				statusCode = reqErr.StatusCode
				code = reqErr.ErrorCode
			} else {
				code = fmt.Sprintf("%T", callErr)
			}
			errObj = map[string]any{
				"step":      len(results),
				"code":      code,
				"retryable": statusCode >= 500 || statusCode == 408 || statusCode == 429,
			}
			break
		}
		results = append(results, result)
		resultsRaw, _ := pyjson.Dumps(results)
		updated := *current
		updated.Status = "running"
		updated.ResultsJSON = string(resultsRaw)
		updated.LeaseID = &lease
		nextLease := s.nowUTC().Add(5 * time.Minute)
		updated.LeaseUntil = &nextLease
		updated.UpdatedAt = s.nowUTC()
		ok := false
		err := s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
			var uerr error
			ok, uerr = store.UpdateMCPWriteOperationCASTx(ctx, tx, &updated, "running", &lease)
			return uerr
		})
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("operation execution lease lost; query its status before retrying")
		}
		current = &updated
	}
	resultsRaw, _ := pyjson.Dumps(results)
	final := *current
	final.Status = status
	final.ResultsJSON = string(resultsRaw)
	final.LeaseID = nil
	final.LeaseUntil = nil
	final.UpdatedAt = s.nowUTC()
	final.ErrorJSON = nil
	if errObj != nil {
		raw, _ := pyjson.Dumps(errObj)
		text := string(raw)
		final.ErrorJSON = &text
	}
	err = s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		ok, uerr := store.UpdateMCPWriteOperationCASTx(ctx, tx, &final, "running", &lease)
		if uerr != nil {
			return uerr
		}
		_ = ok
		return nil
	})
	if err != nil {
		return nil, err
	}
	reloaded, err := s.opts.Store.GetMCPWriteOperation(ctx, row.ID)
	if err != nil || reloaded == nil {
		return operationOut(&final), err
	}
	return operationOut(reloaded), nil
}

// runWrite 对齐上游 capability_tools.run_write：幂等键校验 → 保存 operation → 执行。
func (s *Service) runWrite(ctx context.Context, userID string, ledger *ledgerInfo, kind string, request any, steps []writeStep, idempotencyKey string) (map[string]any, error) {
	key := idempotencyKey
	if key == "" {
		key = newUUID()
	}
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		return nil, ValueError("idempotency_key must contain 1..128 characters")
	}
	row, err := s.saveOperation(ctx, userID, ledger.ID, key, kind, request, steps)
	if err != nil {
		return nil, err
	}
	return s.executeOperation(ctx, row, userID)
}
