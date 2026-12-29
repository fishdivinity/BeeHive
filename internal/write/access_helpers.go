package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/store"
)

// validateSharedLedgerTxReferences 禁止共享账本的非 owner 成员把个人账户或分类
// 的 sync_id 写入 owner 的账本。只校验单笔 Web 交易写路径显式传入的引用字段。
func validateSharedLedgerTxReferences(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, callerID string, payload map[string]any) error {
	if ledger == nil || callerID == ledger.UserID {
		return nil
	}
	accountIDs := make([]string, 0, 3)
	for _, field := range []string{"account_id", "from_account_id", "to_account_id"} {
		raw, exists := payload[field]
		if !exists {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		accountIDs = append(accountIDs, s)
	}
	if len(accountIDs) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(accountIDs)), ",")
		args := make([]any, 0, len(accountIDs)+1)
		args = append(args, ledger.UserID)
		for _, id := range accountIDs {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, `SELECT sync_id FROM user_account_projection WHERE user_id = ? AND sync_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return &UnexpectedError{Err: fmt.Errorf("校验共享账本账户引用：%w", err)}
		}
		owned := make(map[string]bool, len(accountIDs))
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return &UnexpectedError{Err: err}
			}
			owned[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return &UnexpectedError{Err: err}
		}
		rows.Close()
		for _, field := range []string{"account_id", "from_account_id", "to_account_id"} {
			raw, ok := payload[field].(string)
			if !ok || strings.TrimSpace(raw) == "" {
				continue
			}
			if !owned[strings.TrimSpace(raw)] {
				return validationf("write validation failed: %s does not belong to ledger owner's accounts", field)
			}
		}
	}
	if raw, ok := payload["category_id"].(string); ok {
		categoryID := strings.TrimSpace(raw)
		if categoryID != "" {
			var exists string
			err := tx.QueryRowContext(ctx, `SELECT sync_id FROM user_category_projection WHERE user_id = ? AND sync_id = ?`, ledger.UserID, categoryID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return validationf("write validation failed: category_id does not belong to ledger owner's categories")
			}
			if err != nil {
				return &UnexpectedError{Err: fmt.Errorf("校验共享账本分类引用：%w", err)}
			}
		}
	}
	return nil
}

// LedgerMemberUserIDs returns the user ids of all members of the ledger
// identified by ledgerExternalID and accessible to userID. It is used by the
// HTTP layer for post-commit WebSocket fan-out.
func (e *Engine) LedgerMemberUserIDs(ctx context.Context, userID, ledgerExternalID string) ([]string, error) {
	var out []string
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		var ledgerID string
		err := tx.QueryRowContext(ctx, `
			SELECT l.id FROM ledgers l
			LEFT JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
			WHERE l.external_id = ? AND (lm.user_id IS NOT NULL OR l.user_id = ?)
			ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
			LIMIT 1`, userID, ledgerExternalID, userID, userID).Scan(&ledgerID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT user_id FROM ledger_members WHERE ledger_id = ?`, ledgerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) == 0 {
			var owner string
			if err := tx.QueryRowContext(ctx, `SELECT user_id FROM ledgers WHERE id = ?`, ledgerID).Scan(&owner); err == nil {
				out = append(out, owner)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("读账本成员：%w", err)
	}
	return out, nil
}

// SharedResourceRecipient is one non-owner member of a shared ledger owned by
// the writer, mirroring sync/push shared_resource_change fan-out.
type SharedResourceRecipient struct {
	LedgerExternalID string
	UserID           string
}

func (e *Engine) SharedResourceRecipients(ctx context.Context, ownerUserID string) ([]SharedResourceRecipient, error) {
	var out []SharedResourceRecipient
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT l.external_id, lm.user_id, lm.role
			FROM ledgers l
			JOIN ledger_members lm ON lm.ledger_id = l.id
			WHERE l.user_id = ?
			  AND l.id IN (
				SELECT ledger_id FROM ledger_members GROUP BY ledger_id HAVING COUNT(*) > 1
			  )
			ORDER BY l.id, lm.user_id`, ownerUserID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ext, uid, role string
			if err := rows.Scan(&ext, &uid, &role); err != nil {
				return err
			}
			if role == "owner" {
				continue
			}
			out = append(out, SharedResourceRecipient{LedgerExternalID: ext, UserID: uid})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("读共享账本成员：%w", err)
	}
	return out, nil
}

// UserEntityPayload returns the current projection row for a user-global entity.
func (e *Engine) UserEntityPayload(ctx context.Context, userID, entity, syncID string) (map[string]any, error) {
	spec, ok := contract.MergeSpecFor(store.ScopeUser, entity)
	if !ok {
		return nil, nil
	}
	var out map[string]any
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		row, _, found, err := readProjectionPayload(ctx, tx, spec, userID, syncID)
		if err != nil {
			return err
		}
		if found {
			out = row
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("读用户实体投影：%w", err)
	}
	return out, nil
}
