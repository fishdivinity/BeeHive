package read

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func buildWorkspaceTransactionWhere(
	filter WorkspaceTransactionFilter, ledgerIDs []string, useTXIDs bool,
) (string, []any) {
	if len(ledgerIDs) == 0 {
		return "WHERE 1 = 0", nil
	}
	clauses := []string{`ledger_id IN (` + placeholders(len(ledgerIDs)) + `)`}
	args := make([]any, 0, len(ledgerIDs)+8)
	for _, id := range ledgerIDs {
		args = append(args, id)
	}
	if useTXIDs && filter.TXIDs != nil {
		cleaned := make([]string, 0, len(filter.TXIDs))
		for _, id := range filter.TXIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		if len(cleaned) == 0 {
			clauses = append(clauses, "1 = 0")
		} else {
			clauses = append(clauses, `sync_id IN (`+placeholders(len(cleaned))+`)`)
			for _, id := range cleaned {
				args = append(args, id)
			}
		}
		return "WHERE " + strings.Join(clauses, " AND "), args
	}
	if filter.TxType != "" {
		clauses = append(clauses, `tx_type = ?`)
		args = append(args, filter.TxType)
	}
	if filter.AccountName != "" {
		pattern := likePattern(filter.AccountName)
		clauses = append(clauses, `(
			LOWER(COALESCE(account_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(from_account_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(to_account_name, '')) LIKE LOWER(?)
		)`)
		for range 3 {
			args = append(args, pattern)
		}
	}
	if filter.TXSyncID != "" {
		clauses = append(clauses, `sync_id = ?`)
		args = append(args, filter.TXSyncID)
	}
	if filter.TagSyncID != "" {
		clauses = append(clauses, `tag_sync_ids_json LIKE ?`)
		args = append(args, `%"`+filter.TagSyncID+`"%`)
	}
	if filter.CategorySyncID != "" {
		clauses = append(clauses, `category_sync_id = ?`)
		args = append(args, filter.CategorySyncID)
	}
	if filter.AccountSyncID != "" {
		clauses = append(clauses, `(
			account_sync_id = ? OR from_account_sync_id = ? OR to_account_sync_id = ?
		)`)
		for range 3 {
			args = append(args, filter.AccountSyncID)
		}
	}
	if filter.Q != "" {
		pattern := likePattern(filter.Q)
		clauses = append(clauses, `(
			LOWER(COALESCE(note, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(category_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(account_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(from_account_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(to_account_name, '')) LIKE LOWER(?) OR
			LOWER(COALESCE(tags_csv, '')) LIKE LOWER(?)
		)`)
		for range 6 {
			args = append(args, pattern)
		}
	}
	if filter.AmountMin != nil {
		clauses = append(clauses, `amount >= ?`)
		args = append(args, *filter.AmountMin)
	}
	if filter.AmountMax != nil {
		clauses = append(clauses, `amount <= ?`)
		args = append(args, *filter.AmountMax)
	}
	if filter.DateFrom != nil {
		clauses = append(clauses, `happened_at >= ?`)
		args = append(args, formatStoredTime(*filter.DateFrom))
	}
	if filter.DateTo != nil {
		clauses = append(clauses, `happened_at < ?`)
		args = append(args, formatStoredTime(*filter.DateTo))
	}
	return "WHERE " + strings.Join(clauses, " AND "), args
}

type workspaceLedgerMeta struct {
	ExternalID     string
	Name           string
	SourceChangeID int64
	OwnerID        string
}

// WorkspaceTransactions 跨可见账本分页查询交易并按时间排序。
func (s *Service) WorkspaceTransactions(
	ctx context.Context, userID string, filter WorkspaceTransactionFilter,
) (WorkspaceTransactionPageOut, error) {
	limit, err := resolveLimit(filter.Limit, 20, 2000)
	if err != nil {
		return WorkspaceTransactionPageOut{}, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return WorkspaceTransactionPageOut{}, err
	}
	offset := filter.Offset
	out := WorkspaceTransactionPageOut{
		Items: []WorkspaceTransactionOut{}, Limit: limit, Offset: offset,
	}
	err = s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledgers, err := s.loadLedgerViewsTx(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		if len(ledgers) == 0 {
			return nil
		}
		ledgerIDs := make([]string, 0, len(ledgers))
		metaByID := make(map[string]workspaceLedgerMeta, len(ledgers))
		actorIDs := make(map[string]struct{})
		for _, ledger := range ledgers {
			ledgerIDs = append(ledgerIDs, ledger.ID)
			metaByID[ledger.ID] = workspaceLedgerMeta{
				ExternalID: ledger.ExternalID, Name: ledger.Name,
				SourceChangeID: ledger.SourceChangeID, OwnerID: ledger.UserID,
			}
			if ledger.UserID != "" {
				actorIDs[ledger.UserID] = struct{}{}
			}
		}
		where, baseArgs := buildWorkspaceTransactionWhere(filter, ledgerIDs, false)
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_tx_projection `+where, baseArgs...).Scan(&out.Total); err != nil {
			return fmt.Errorf("统计 workspace 交易：%w", err)
		}
		queryArgs := append(append([]any(nil), baseArgs...), limit, offset)
		rows, err := tx.QueryContext(ctx,
			`SELECT `+txProjectionColumns+` FROM read_tx_projection `+where+
				` ORDER BY happened_at DESC, tx_index DESC LIMIT ? OFFSET ?`, queryArgs...)
		if err != nil {
			return fmt.Errorf("查询 workspace 交易：%w", err)
		}
		projected := make([]txProjectionRow, 0)
		for rows.Next() {
			row, err := scanTxProjectionRow(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描 workspace 交易：%w", err)
			}
			projected = append(projected, row)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读 workspace 交易：%w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("关闭 workspace 交易游标：%w", err)
		}
		for _, row := range projected {
			if creator := derefOrEmpty(row.CreatedByUserID); creator != "" {
				actorIDs[creator] = struct{}{}
			}
			if editor := derefOrEmpty(row.LastEditedByUserID); editor != "" {
				actorIDs[editor] = struct{}{}
			}
		}
		infos, err := loadUserInfoMapTx(ctx, tx, actorIDs)
		if err != nil {
			return err
		}
		for _, row := range projected {
			meta, ok := metaByID[row.ProjectionLedgerID]
			if !ok {
				continue
			}
			dto := txProjectionToDTO(row, meta.SourceChangeID, meta.ExternalID, meta.Name)
			s.applyWorkspaceActors(&dto, row, meta.OwnerID, infos)
			out.Items = append(out.Items, dto)
		}
		return nil
	})
	if err != nil {
		return WorkspaceTransactionPageOut{}, err
	}
	if out.Items == nil {
		out.Items = []WorkspaceTransactionOut{}
	}
	return out, nil
}
