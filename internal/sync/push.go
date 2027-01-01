package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

type itemOutcome struct {
	result        ItemResult
	accepted      bool
	rejected      bool
	conflict      bool
	sample        *ConflictSample
	writtenCursor int64
	touchedLedger *TouchedLedger
	touchedUser   bool
	sharedType    string
	sharedEvent   *SharedResourceEvent
}

// Push 校验并顺序应用一批同步变更，按 scope 写入账本或用户投影。
func (e *Engine) Push(ctx context.Context, userID string, req PushRequest) (*PushResponse, error) {
	if err := validatePushRequest(req); err != nil {
		return nil, err
	}
	// 写锁先于事务与取号：并发的同账本/同用户 push 在这里串行。
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	now := e.now()
	resp := &PushResponse{
		ConflictSamples: make([]ConflictSample, 0),
		ServerTimestamp: now,
	}
	allResults := make([]ItemResult, 0, len(req.Changes))
	seenLedgers := map[string]bool{}
	seenShared := map[string]bool{}

	gcCtx, collector := attach.WithGCCollector(ctx, e.attachmentStorageRoot)
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := validateDeviceTx(ctx, tx, userID, req.DeviceID, now); err != nil {
			return err
		}
		if req.PreTx != nil {
			if err := req.PreTx(ctx, tx); err != nil {
				return err
			}
		}
		var maxCursor int64
		for _, change := range req.Changes {
			out, err := e.processChange(gcCtx, tx, userID, req.DeviceID, req.ReturnResults, now, change)
			if err != nil {
				return err
			}
			allResults = append(allResults, out.result)
			if out.accepted {
				resp.Accepted++
			}
			if out.rejected {
				resp.Rejected++
			}
			if out.conflict {
				resp.ConflictCount++
				if out.sample != nil && len(resp.ConflictSamples) < MaxConflictSamples {
					resp.ConflictSamples = append(resp.ConflictSamples, *out.sample)
				}
			}
			if out.writtenCursor > maxCursor {
				maxCursor = out.writtenCursor
			}
			if out.touchedUser {
				resp.TouchedUserGlobal = true
			}
			if out.sharedType != "" && !seenShared[out.sharedType] {
				seenShared[out.sharedType] = true
				resp.SharedResourceTypes = append(resp.SharedResourceTypes, out.sharedType)
			}
			if out.sharedEvent != nil {
				resp.SharedEvents = append(resp.SharedEvents, *out.sharedEvent)
			}
			if out.touchedLedger != nil && !seenLedgers[out.touchedLedger.ExternalID] {
				seenLedgers[out.touchedLedger.ExternalID] = true
				resp.TouchedLedgers = append(resp.TouchedLedgers, *out.touchedLedger)
			}
		}
		if maxCursor == 0 {
			access, err := e.access.LedgersForUserTx(ctx, tx, userID)
			if err != nil {
				return err
			}
			if len(access) > 0 {
				placeholders := strings.TrimSuffix(strings.Repeat("?,", len(access)), ",")
				args := make([]any, 0, len(access))
				for _, lg := range access {
					args = append(args, lg.ID)
				}
				var fallback sql.NullInt64
				query := `SELECT MAX(seq) FROM change_log WHERE scope = 'ledger' AND ledger_id IN (` + placeholders + `)`
				if err := tx.QueryRowContext(ctx, query, args...).Scan(&fallback); err != nil {
					return fmt.Errorf("读兜底 cursor：%w", err)
				}
				if fallback.Valid {
					maxCursor = fallback.Int64
				}
			}
		}
		resp.ServerCursor = maxCursor
		if err := collector.Flush(gcCtx, tx); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		collector.Rollback(nil)
		return nil, err
	}
	collector.Unlink(nil)
	if req.ReturnResults {
		resp.Results = allResults
	} else {
		resp.Results = nil
	}
	return resp, nil
}

func validatePushRequest(req PushRequest) error {
	if strings.TrimSpace(req.DeviceID) == "" {
		return ErrInvalidDevice
	}
	for i, change := range req.Changes {
		if change.Action != ActionUpsert && change.Action != ActionDelete {
			return fmt.Errorf("%w: change[%d] action %q", ErrInvalidRequest, i, change.Action)
		}
		if !isKnownEntity(change.EntityType) {
			return fmt.Errorf("%w: change[%d] entity_type %q（已知：%s）",
				ErrUnknownEntity, i, change.EntityType, strings.Join(knownEntityList(), ","))
		}
		if change.EntitySyncID == "" {
			return fmt.Errorf("%w: change[%d] entity_sync_id 为空", ErrMalformedPayload, i)
		}
		if change.Payload == nil {
			return fmt.Errorf("%w: change[%d] payload 不是对象", ErrMalformedPayload, i)
		}
		if change.UpdatedAt.IsZero() {
			return fmt.Errorf("%w: change[%d] updated_at 缺失", ErrInvalidRequest, i)
		}
		if change.OperationID != nil {
			n := len(*change.OperationID)
			if n < 1 || n > 64 {
				return fmt.Errorf("%w: change[%d] operation_id 长度必须在 1..64", ErrInvalidRequest, i)
			}
		}
		if change.RestoreAfterChangeID != nil && *change.RestoreAfterChangeID <= 0 {
			return fmt.Errorf("%w: change[%d] restore_after_change_id 必须为正", ErrInvalidRequest, i)
		}
		if err := validatePayloadShape(change.Payload); err != nil {
			return fmt.Errorf("change[%d]: %w", i, err)
		}
	}
	return nil
}

func validatePayloadShape(payload map[string]any) error {
	if v, ok := payload["syncId"]; ok && v != nil {
		if _, isString := v.(string); !isString {
			return fmt.Errorf("%w: syncId 必须是字符串", ErrMalformedPayload)
		}
	}
	if v, ok := payload["tagIds"]; ok && v != nil {
		switch v.(type) {
		case []any, []string:
		default:
			return fmt.Errorf("%w: tagIds 必须是数组或 null", ErrMalformedPayload)
		}
	}
	if v, ok := payload["attachments"]; ok && v != nil {
		switch v.(type) {
		case []any, []string:
		default:
			return fmt.Errorf("%w: attachments 必须是数组或 null", ErrMalformedPayload)
		}
	}
	if v, ok := payload["tags"]; ok && v != nil {
		switch v.(type) {
		case string, []any, []string:
		default:
			return fmt.Errorf("%w: tags 必须是字符串、数组或 null", ErrMalformedPayload)
		}
	}
	return nil
}

func (e *Engine) processChange(ctx context.Context, tx *sql.Tx, userID, deviceID string, returnResults bool, now time.Time, change PushChange) (itemOutcome, error) {
	out := itemOutcome{result: ItemResult{Status: "rejected"}}
	opID := ""
	if change.OperationID != nil {
		opID = *change.OperationID
	}
	var previous *Receipt
	if opID != "" && e.receipts != nil {
		var err error
		previous, err = e.receipts.GetReceipt(ctx, tx, deviceID, opID)
		if err != nil {
			return out, fmt.Errorf("读幂等回执：%w", err)
		}
	}

	isUser := userGlobalEntities[change.EntityType]
	var ledger *LedgerRef
	if !isUser {
		ledgerExt := ""
		if change.LedgerID != nil {
			ledgerExt = *change.LedgerID
		}
		if change.LedgerID == nil || ledgerExt == "" {
			out.result.Reason = ReasonMissingLedger
			out.rejected = true
			return out, nil
		}
		ref, err := e.access.LedgerByExternalIDTx(ctx, tx, userID, ledgerExt)
		if err != nil {
			return out, err
		}
		if ref == nil {
			if previous != nil {
				out.result.Reason = ReasonLedgerUnavailable
				out.rejected = true
				return out, nil
			}
			ref, err = e.createLedgerTx(ctx, tx, userID, ledgerExt, now)
			if err != nil {
				return out, err
			}
		}
		ledger = ref
		if ledger.Role != "" && ledger.Role != "owner" &&
			(change.EntityType == "ledger" || change.EntityType == "ledger_snapshot") {
			out.result.Reason = ReasonLedgerOwnerRequired
			out.rejected = true
			return out, nil
		}
		// 账本域实体统一按成员角色鉴权：viewer 与未知角色严格只读，逐项拒绝且不落回执。
		// 放在 owner-only 规则之后以保留 ledger/ledger_snapshot 的既有 reason；
		// 放在回执重放和任何写入之前，避免历史回执或拒绝项产生副作用。
		if !store.CanWriteLedgerRole(ledger.Role) {
			out.result.Reason = ReasonViewerWriteForbidden
			out.rejected = true
			return out, nil
		}
	}

	var (
		latest *store.Change
		err    error
	)
	if isUser {
		latest, err = latestChangeFor(ctx, tx, ScopeUser, userID, "", userID, change.EntityType, change.EntitySyncID)
	} else {
		v := ledger.ID
		latest, err = latestChangeFor(ctx, tx, ScopeLedger, ledger.ID, v, ledger.UserID, change.EntityType, change.EntitySyncID)
	}
	if err != nil {
		return out, err
	}

	if previous != nil {
		var expectedLedger *string
		if !isUser {
			v := ledger.ID
			expectedLedger = &v
		}
		if previous.EntityType != change.EntityType ||
			previous.EntitySyncID != change.EntitySyncID ||
			!sameStringPtr(previous.LedgerID, expectedLedger) ||
			previous.Action != change.Action {
			out.result.Reason = ReasonOperationIdentityMismatch
			out.rejected = true
			return out, nil
		}
		out.accepted = true
		out.result.Status = "accepted"
		cid := previous.ChangeID
		out.result.ChangeID = &cid
		if returnResults && latest != nil &&
			(previous.ChangeID != latest.Seq || change.ChangedFields != nil) {
			ext := UserGlobalSentinel
			if !isUser {
				ext = ledger.ExternalID
			}
			winner, err := e.winnerForStoredChange(ctx, tx, latest, ext)
			if err != nil {
				return out, err
			}
			out.result.Winner = winner
		}
		return out, nil
	}

	if !isUser && change.EntityType == "transaction" && e.movedTransactions != nil {
		moved, err := e.movedTransactions(ctx, tx, ledger.ID, change.EntitySyncID)
		if err != nil {
			return out, err
		}
		if moved {
			out.rejected = true
			out.conflict = true
			out.result.Status = "conflict"
			out.result.Reason = ReasonTransactionMoved
			sample := &ConflictSample{
				Reason:       ReasonTransactionMoved,
				LedgerID:     change.LedgerID,
				EntityType:   change.EntityType,
				EntitySyncID: change.EntitySyncID,
			}
			if latest != nil {
				cid := latest.Seq
				out.result.ChangeID = &cid
				sample.ExistingChangeID = &cid
				if returnResults && latest.Action == ActionDelete {
					winner, err := e.winnerForStoredChange(ctx, tx, latest, ledger.ExternalID)
					if err != nil {
						return out, err
					}
					out.result.Winner = winner
				}
			}
			out.sample = sample
			return out, nil
		}
	}

	incoming := ClampIncoming(change.UpdatedAt, now)
	payload := cloneMap(change.Payload)

	// changed_fields 是旧服务端兼容的局部补丁：先合成完整 payload 再应用。
	if change.ChangedFields != nil && latest != nil && latest.Action != ActionDelete &&
		change.Action != ActionDelete && !isUser && ledger != nil &&
		(change.EntityType == "transaction" || change.EntityType == "ledger") {
		patch := map[string]any{}
		for _, key := range change.ChangedFields {
			if v, ok := change.Payload[key]; ok {
				patch[key] = v
			}
		}
		if change.EntityType == "transaction" {
			spec, _ := contract.MergeSpecFor(ScopeLedger, "transaction")
			merged, _, _, err := mergeWithExisting(ctx, tx, spec, ledger.ID, change.EntitySyncID, patch)
			if err != nil {
				return out, err
			}
			payload = merged
		} else {
			base, err := e.mergedPayloadForStoredChange(ctx, tx, latest)
			if err != nil {
				return out, err
			}
			maps.Copy(base, patch)
			payload = base
		}
	}

	if !isUser && change.EntityType == "transaction" {
		if !isTruthy(payload["updatedByUserId"]) {
			payload["updatedByUserId"] = userID
		}
		if !isTruthy(payload["createdByUserId"]) {
			var creator sql.NullString
			err := tx.QueryRowContext(ctx,
				`SELECT created_by_user_id FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`,
				ledger.ID, change.EntitySyncID).Scan(&creator)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, fmt.Errorf("读交易创建人：%w", err)
			}
			if creator.Valid && creator.String != "" {
				payload["createdByUserId"] = creator.String
			} else {
				payload["createdByUserId"] = userID
			}
		}
	}

	scope := ScopeUser
	scopeKey := userID
	specScope := ScopeUser
	changeUserID := userID
	if !isUser {
		scope = ScopeLedger
		scopeKey = ledger.ID
		specScope = ScopeLedger
		changeUserID = ledger.UserID
	}

	dec := DecideLWW(LWWInput{
		Existing:             latest,
		IncomingUpdatedAt:    incoming,
		IncomingDeviceID:     deviceID,
		Action:               change.Action,
		EntityType:           change.EntityType,
		Payload:              payload,
		RestoreAfterChangeID: change.RestoreAfterChangeID,
		OperationID:          opID,
	})
	switch dec.Outcome {
	case OutcomeConflict:
		out.rejected = true
		out.result.Status = "conflict"
		out.result.Reason = dec.Reason
		if dec.Reason != ReasonRestoreVersionMismatch {
			out.conflict = true
		}
		if latest != nil {
			cid := latest.Seq
			out.result.ChangeID = &cid
			if returnResults && (dec.Reason != ReasonRestoreVersionMismatch || returnResults) {
				ext := UserGlobalSentinel
				if !isUser {
					ext = ledger.ExternalID
				}
				winner, err := e.winnerForStoredChange(ctx, tx, latest, ext)
				if err != nil {
					return out, err
				}
				out.result.Winner = winner
			}
		}
		if dec.Reason != ReasonRestoreVersionMismatch {
			sample := &ConflictSample{
				Reason:       dec.Reason,
				LedgerID:     change.LedgerID,
				EntityType:   change.EntityType,
				EntitySyncID: change.EntitySyncID,
			}
			if latest != nil {
				cid := latest.Seq
				sample.ExistingChangeID = &cid
			}
			out.sample = sample
		}
		return out, nil
	case OutcomeReplay:
		out.accepted = true
		out.result.Status = "accepted"
		if latest != nil {
			cid := latest.Seq
			out.result.ChangeID = &cid
		}
		return out, nil
	case OutcomeAccept:
		// 继续走下方事件写入与投影物化。
	default:
		return out, fmt.Errorf("unknown LWW outcome %v", dec.Outcome)
	}

	// wire event：保留客户端原始键/值/空串/null/缺键；只含上面允许的补齐
	// （changed_fields 展开与 transaction 身份注入）。投影物化在下面独立进行。
	// 投影物化输入：以 wire event 为输入走 merge / category 兼容 / syncId 默认值；
	// 不修改 wire event，也不把旧投影字段写回 change_log 或 entity。
	effective := cloneMap(payload)
	if change.Action == ActionUpsert {
		if s := looseString(effective["syncId"]); s == nil || *s == "" {
			effective["syncId"] = change.EntitySyncID
		}
		if spec, ok := contract.MergeSpecFor(specScope, change.EntityType); ok {
			if !isUser && change.EntityType == "transaction" && !isTruthy(effective["updatedByUserId"]) {
				effective["updatedByUserId"] = userID
			}
			merged, _, _, err := mergeWithExisting(ctx, tx, spec, scopeKey, change.EntitySyncID, effective)
			if err != nil {
				return out, err
			}
			effective = merged
		}
	}
	// issue #126：分类 upsert 完整性校验放在幂等回放、删除冲突、LWW 与 legacy
	// replay 判定之后、写 change_log 之前：非法数据直接 rejected，不落事件/投影、
	// 不广播；通过后把规范化字段回写 wire，保持事件流、WS 与投影一致。
	if isUser && change.EntityType == "category" && change.Action == ActionUpsert {
		validated, reason, err := validateCategoryUpsertPayload(ctx, tx, userID, change.EntitySyncID, effective)
		if err != nil {
			return out, err
		}
		if reason != "" {
			out.rejected = true
			out.result.Reason = reason
			return out, nil
		}
		normalized, iconChanged := write.EnsureMaterialCategoryIconState(validated)
		updatedPayload := cloneMap(payload)
		if _, ok := updatedPayload["name"]; ok {
			updatedPayload["name"] = validated["name"]
		}
		if _, ok := updatedPayload["kind"]; ok {
			updatedPayload["kind"] = validated["kind"]
		}
		_, hasParentID := updatedPayload["parentSyncId"]
		_, hasParentName := updatedPayload["parentName"]
		if hasParentID || hasParentName {
			if v, ok := validated["parentSyncId"]; ok && v != nil {
				updatedPayload["parentSyncId"] = v
			}
			if v, ok := validated["parentName"]; ok && v != nil {
				updatedPayload["parentName"] = v
			}
		}
		if iconChanged {
			updatedPayload["icon"] = normalized["icon"]
		}
		payload = updatedPayload
		effective = normalized
	}
	payloadBytes, err := e.encodePayload(payload)
	if err != nil {
		return out, err
	}
	var ledgerIDPtr *string
	if !isUser {
		v := ledger.ID
		ledgerIDPtr = &v
	}
	row := store.Change{
		Scope:             scope,
		ScopeKey:          scopeKey,
		LedgerID:          ledgerIDPtr,
		UserID:            changeUserID,
		EntityType:        change.EntityType,
		EntitySyncID:      change.EntitySyncID,
		Action:            change.Action,
		Payload:           payloadBytes,
		UpdatedAt:         incoming,
		UpdatedByDeviceID: &deviceID,
		UpdatedByUserID:   &userID,
	}
	if err := store.Append(ctx, tx, &row); err != nil {
		return out, err
	}

	if isUser {
		if change.Action == ActionDelete {
			handler := userDeleteDispatch[change.EntityType]
			if handler == nil {
				return out, fmt.Errorf("%w: %s", ErrUnknownEntity, change.EntityType)
			}
			if err := handler(ctx, tx, e, nil, userID, change.EntitySyncID); err != nil {
				return out, err
			}
		} else {
			handler := userUpsertDispatch[change.EntityType]
			if handler == nil {
				return out, fmt.Errorf("%w: %s", ErrUnknownEntity, change.EntityType)
			}
			if err := handler(ctx, tx, e, nil, userID, row.Seq, change.EntitySyncID, effective, now); err != nil {
				return out, err
			}
		}
	} else {
		switch {
		case change.EntityType == "ledger":
			if change.Action != ActionDelete {
				if err := applyLedgerMeta(ctx, tx, ledger.ID, effective); err != nil {
					return out, err
				}
			}
		case change.EntityType == "ledger_snapshot":
			// 元数据行只进事件流；快照在 /sync/full 按需组装。
		case change.Action == ActionDelete:
			handler := ledgerDeleteDispatch[change.EntityType]
			if handler == nil {
				return out, fmt.Errorf("%w: %s", ErrUnknownEntity, change.EntityType)
			}
			if err := handler(ctx, tx, e, ledger, changeUserID, change.EntitySyncID); err != nil {
				return out, err
			}
		default:
			handler := ledgerUpsertDispatch[change.EntityType]
			if handler == nil {
				return out, fmt.Errorf("%w: %s", ErrUnknownEntity, change.EntityType)
			}
			if err := handler(ctx, tx, e, ledger, changeUserID, row.Seq, change.EntitySyncID, effective, now); err != nil {
				return out, err
			}
		}
	}

	if err := store.UpsertEntity(ctx, tx, &store.Entity{
		ScopeKey:          scopeKey,
		EntityType:        change.EntityType,
		SyncID:            change.EntitySyncID,
		Payload:           payloadBytes,
		Deleted:           change.Action == ActionDelete,
		SourceSeq:         row.Seq,
		UpdatedAt:         incoming,
		UpdatedByDeviceID: deviceID,
	}); err != nil {
		return out, err
	}

	if opID != "" && e.receipts != nil {
		var recLedger *string
		if ledgerIDPtr != nil {
			v := *ledgerIDPtr
			recLedger = &v
		}
		if err := e.receipts.PutReceipt(ctx, tx, &Receipt{
			DeviceID:     deviceID,
			OperationID:  opID,
			ChangeID:     row.Seq,
			LedgerID:     recLedger,
			EntityType:   change.EntityType,
			EntitySyncID: change.EntitySyncID,
			Action:       change.Action,
		}); err != nil {
			return out, fmt.Errorf("写幂等回执：%w", err)
		}
	}

	out.accepted = true
	out.writtenCursor = row.Seq
	out.result.Status = "accepted"
	cid := row.Seq
	out.result.ChangeID = &cid
	if returnResults && change.ChangedFields != nil {
		ext := UserGlobalSentinel
		if !isUser {
			ext = ledger.ExternalID
			out.touchedLedger = &TouchedLedger{InternalID: ledger.ID, ExternalID: ledger.ExternalID}
		} else {
			out.touchedUser = true
			if change.EntityType == "category" || change.EntityType == "account" || change.EntityType == "tag" {
				out.sharedType = change.EntityType
				eventPayload := payload
				if change.EntityType == "account" && change.Action != ActionDelete {
					eventPayload = effective
				}
				out.sharedEvent = newSharedEvent(change, eventPayload)
			}
		}
		winner, err := e.winnerForStoredChange(ctx, tx, &row, ext)
		if err != nil {
			return out, err
		}
		out.result.Winner = winner
		return out, nil
	}
	if isUser {
		out.touchedUser = true
		if change.EntityType == "category" || change.EntityType == "account" || change.EntityType == "tag" {
			out.sharedType = change.EntityType
			eventPayload := payload
			if change.EntityType == "account" && change.Action != ActionDelete {
				eventPayload = effective
			}
			out.sharedEvent = newSharedEvent(change, eventPayload)
		}
	} else {
		out.touchedLedger = &TouchedLedger{InternalID: ledger.ID, ExternalID: ledger.ExternalID}
	}
	return out, nil
}

func newSharedEvent(change PushChange, effective map[string]any) *SharedResourceEvent {
	payload := cloneMap(effective)
	if s := looseString(payload["syncId"]); s == nil || *s == "" {
		payload["syncId"] = change.EntitySyncID
	}
	return &SharedResourceEvent{
		ResourceType: change.EntityType,
		Action:       change.Action,
		SyncID:       change.EntitySyncID,
		Payload:      payload,
	}
}
