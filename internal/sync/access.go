package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ledgerMemberAccess 以 ledger_members 为权限来源；缺少成员行的 owner
// （ledgers.user_id）也按 owner 处理。共享账本的 owner 与 editor 都通过成员行访问。
type ledgerMemberAccess struct{}

func scanLedgerRef(scanner interface{ Scan(dest ...any) error }) (*LedgerRef, error) {
	var (
		ref      LedgerRef
		name     sql.NullString
		currency sql.NullString
		month    sql.NullInt64
	)
	if err := scanner.Scan(&ref.ID, &ref.UserID, &ref.ExternalID, &name, &currency, &month, &ref.Role); err != nil {
		return nil, err
	}
	ref.Name = name.String
	if currency.Valid && currency.String != "" {
		ref.Currency = currency.String
	} else {
		ref.Currency = "CNY"
	}
	if month.Valid && month.Int64 > 0 {
		ref.MonthStartDay = int(month.Int64)
	} else {
		ref.MonthStartDay = 1
	}
	if ref.Role == "" {
		ref.Role = "owner"
	}
	return &ref, nil
}

const ledgerRefColumns = `l.id, l.user_id, l.external_id, l.name, l.currency,
	l.month_start_day, COALESCE(lm.role, 'owner')`

// LedgerByExternalIDTx 在事务内按外部 ID 解析调用方可访问的账本，并返回其角色。
func (ledgerMemberAccess) LedgerByExternalIDTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (*LedgerRef, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT `+ledgerRefColumns+`
		FROM ledgers l
		LEFT JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE l.external_id = ? AND (lm.user_id IS NOT NULL OR l.user_id = ?)
		ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
		LIMIT 1`, userID, externalID, userID, userID)
	ref, err := scanLedgerRef(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("按 external_id 读账本：%w", err)
	}
	return ref, nil
}

// LedgersForUserTx 在事务内列出调用方作为成员或历史 owner 可访问的账本。
func (ledgerMemberAccess) LedgersForUserTx(ctx context.Context, tx *sql.Tx, userID string) ([]LedgerRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+ledgerRefColumns+`
		FROM ledgers l
		LEFT JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE lm.user_id IS NOT NULL OR l.user_id = ?
		ORDER BY l.created_at DESC, l.external_id ASC`, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("列举账本：%w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []LedgerRef
	for rows.Next() {
		ref, err := scanLedgerRef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ref)
	}
	return out, rows.Err()
}
