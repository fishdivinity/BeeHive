package mcp

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// sourceInput 对齐上游 workflow_tools.SourceInput（已通过 schema 校验）。
type sourceInput struct {
	SourceSystem string
	SourceID     string
	OrderID      *string
	FileSHA256   *string
	RowNumber    *int64
}

func parseSourceInput(raw map[string]any) sourceInput {
	src := sourceInput{}
	if v, ok := raw["source_system"].(string); ok {
		src.SourceSystem = v
	}
	if v, ok := raw["source_id"].(string); ok {
		src.SourceID = v
	}
	if v, ok := raw["order_id"].(string); ok {
		src.OrderID = &v
	}
	if v, ok := raw["file_sha256"].(string); ok {
		src.FileSHA256 = &v
	}
	if v, ok := raw["row_number"]; ok && v != nil {
		if n, ok := jsonInt(v); ok {
			src.RowNumber = &n
		}
	}
	return src
}

// metadata 生成来源引用 metadata（排除 source_system/source_id，省略 nil）。
func (src sourceInput) metadata() map[string]any {
	out := map[string]any{}
	if src.OrderID != nil {
		out["order_id"] = *src.OrderID
	}
	if src.FileSHA256 != nil {
		out["file_sha256"] = *src.FileSHA256
	}
	if src.RowNumber != nil {
		out["row_number"] = *src.RowNumber
	}
	return out
}

func sourceOut(ref *store.MCPSourceReference) map[string]any {
	meta := map[string]any{}
	if strings.TrimSpace(ref.MetadataJSON) != "" {
		_ = decodeJSONUseNumber([]byte(ref.MetadataJSON), &meta)
		if meta == nil {
			meta = map[string]any{}
		}
	}
	return map[string]any{
		"id":            ref.ID,
		"sync_id":       ref.TxSyncID,
		"source_system": ref.SourceSystem,
		"source_id":     ref.SourceID,
		"metadata":      meta,
	}
}

func (s *Service) findSourceRef(ctx context.Context, q queryer, ledgerID, sourceSystem, sourceID string) (*store.MCPSourceReference, error) {
	var (
		ref     store.MCPSourceReference
		created string
	)
	err := q.QueryRowContext(ctx, `SELECT id, ledger_id, tx_sync_id, source_system, source_id,
		metadata_json, created_by_user_id, created_at FROM mcp_source_references
		WHERE ledger_id = ? AND source_system = ? AND source_id = ?`, ledgerID, sourceSystem, sourceID).
		Scan(&ref.ID, &ref.LedgerID, &ref.TxSyncID, &ref.SourceSystem, &ref.SourceID,
			&ref.MetadataJSON, &ref.CreatedByUserID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ref.CreatedAt, _ = parseStoredTime(created)
	return &ref, nil
}

func (s *Service) txExists(ctx context.Context, q queryer, ledgerID, syncID string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`, ledgerID, syncID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// linkSource 对齐上游 workflow_tools._link_source。
func (s *Service) linkSource(ctx context.Context, tx *sql.Tx, userID string, ledger *ledgerInfo, syncID string, src sourceInput, importPlanID string) (map[string]any, error) {
	exists, err := s.txExists(ctx, tx, ledger.ID, syncID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ValueError("Source target transaction not found")
	}
	existing, err := s.findSourceRef(ctx, tx, ledger.ID, src.SourceSystem, src.SourceID)
	if err != nil {
		return nil, err
	}
	now := s.nowUTC()
	if existing != nil {
		meta := decodeJSONObject(existing.MetadataJSON)
		if importPlanID != "" {
			if reserved, _ := meta["_reserved"].(bool); reserved {
				if plan, _ := meta["import_plan_id"].(string); plan == importPlanID {
					delete(meta, "_reserved")
					if _, err := tx.ExecContext(ctx, `UPDATE mcp_source_references SET tx_sync_id = ?, metadata_json = ? WHERE id = ?`,
						syncID, encodeJSON(meta), existing.ID); err != nil {
						return nil, err
					}
					existing.TxSyncID = syncID
					existing.MetadataJSON = encodeJSON(meta)
					return sourceOut(existing), nil
				}
			}
		}
		if existing.TxSyncID != syncID {
			return nil, ValueError("SOURCE_CONFLICT: external identity already belongs to another transaction")
		}
		return sourceOut(existing), nil
	}
	ref := &store.MCPSourceReference{
		ID: newUUID(), LedgerID: ledger.ID, TxSyncID: syncID,
		SourceSystem: src.SourceSystem, SourceID: src.SourceID,
		MetadataJSON: encodeJSON(src.metadata()), CreatedByUserID: userID, CreatedAt: now,
	}
	if err := store.InsertMCPSourceReferenceTx(ctx, tx, ref); err != nil {
		return nil, err
	}
	uid := userID
	lid := ledger.ID
	if err := store.InsertAuditLogTx(ctx, tx, &uid, &lid, "mcp_source_link",
		map[string]any{"reference_id": ref.ID, "sync_id": syncID}, now); err != nil {
		return nil, err
	}
	return sourceOut(ref), nil
}

// reserveSource 在导入计划执行前预留来源身份。
func (s *Service) reserveSource(ctx context.Context, tx *sql.Tx, userID string, ledger *ledgerInfo, planID string, itemIndex int, src sourceInput) error {
	meta := src.metadata()
	meta["import_plan_id"] = planID
	meta["_reserved"] = true
	ref := &store.MCPSourceReference{
		ID: newUUID(), LedgerID: ledger.ID,
		TxSyncID:     "pending:" + planID + ":" + itoa(itemIndex),
		SourceSystem: src.SourceSystem, SourceID: src.SourceID,
		MetadataJSON: encodeJSON(meta), CreatedByUserID: userID, CreatedAt: s.nowUTC(),
	}
	return store.InsertMCPSourceReferenceTx(ctx, tx, ref)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "unique constraint") || strings.Contains(s, "duplicate key") || strings.Contains(s, "constraint failed: unique")
}

var _ = time.Now
