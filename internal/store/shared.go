package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SharedLedger 是共享账本访问判定所需的最小账本视图。
// MonthStartDay 已归一化到 >=1，Currency 已回退到 CNY。
type SharedLedger struct {
	ID            string
	UserID        string
	ExternalID    string
	Name          *string
	Currency      string
	MonthStartDay int
}

// SharedLedgerAccess 返回调用方可访问的账本及调用方角色。
// 角色不足或非成员由业务层统一映射为 404，不在这里区分。
type SharedLedgerAccess struct {
	Ledger SharedLedger
	Role   string
}

// LedgerWriteRoles 返回账本可写角色；viewer 严格只读。
// 每次返回新切片，调用方可直接传给 Scope.RequiredRoles。
func LedgerWriteRoles() []string { return []string{"owner", "editor"} }

// CanWriteLedgerRole 判断账本成员角色是否具备写权限（owner/editor）。
func CanWriteLedgerRole(role string) bool { return role == "owner" || role == "editor" }

// SharedLedgerAccessTx 查找调用方作为成员可访问的账本。
// 访问权限严格以 ledger_members 行为准，不按 ledgers.user_id 回退；
// 缺少 owner 成员行的账本已由同步接入迁移回填。
// 同一 external_id 可能对应多个用户的账本；优先返回调用方自己名下的那个，
// 与 write/sync 的账本解析排序保持一致。
func SharedLedgerAccessTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (*SharedLedgerAccess, error) {
	var (
		out      SharedLedgerAccess
		name     sql.NullString
		currency sql.NullString
		month    sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT l.id, l.user_id, l.external_id, l.name, l.currency, l.month_start_day,
			lm.role
		FROM ledgers l
		JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE l.external_id = ? AND lm.user_id = ?
		ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
		LIMIT 1`, userID, externalID, userID, userID).
		Scan(&out.Ledger.ID, &out.Ledger.UserID, &out.Ledger.ExternalID, &name, &currency, &month, &out.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读共享账本 %q：%w", externalID, err)
	}
	if name.Valid {
		v := name.String
		out.Ledger.Name = &v
	}
	out.Ledger.Currency = "CNY"
	if currency.Valid && currency.String != "" {
		out.Ledger.Currency = currency.String
	}
	out.Ledger.MonthStartDay = 1
	if month.Valid && month.Int64 > 0 {
		out.Ledger.MonthStartDay = int(month.Int64)
	}
	return &out, nil
}

// SharedLedgerExistsByExternalIDTx 判断是否存在该 external_id 的账本（任意 owner）。
// 用于区分"账本不存在"与"账本存在但调用方无成员/角色权限"的访问拒绝计数。
func SharedLedgerExistsByExternalIDTx(ctx context.Context, tx *sql.Tx, externalID string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM ledgers WHERE external_id = ? LIMIT 1`, externalID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查账本是否存在 %q：%w", externalID, err)
	}
	return true, nil
}

// SharedLedgerByIDTx 按内部主键读取账本。
func SharedLedgerByIDTx(ctx context.Context, tx *sql.Tx, id string) (*SharedLedger, error) {
	var (
		out      SharedLedger
		name     sql.NullString
		currency sql.NullString
		month    sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, user_id, external_id, name, currency, month_start_day
		FROM ledgers WHERE id = ?`, id).
		Scan(&out.ID, &out.UserID, &out.ExternalID, &name, &currency, &month)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("按 id 读账本 %q：%w", id, err)
	}
	if name.Valid {
		v := name.String
		out.Name = &v
	}
	out.Currency = "CNY"
	if currency.Valid && currency.String != "" {
		out.Currency = currency.String
	}
	out.MonthStartDay = 1
	if month.Valid && month.Int64 > 0 {
		out.MonthStartDay = int(month.Int64)
	}
	return &out, nil
}

// SetSharedLedgerOwnerTx 同步 ledgers.user_id 为新 owner。
func SetSharedLedgerOwnerTx(ctx context.Context, tx *sql.Tx, ledgerID, userID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE ledgers SET user_id = ? WHERE id = ?`, userID, ledgerID); err != nil {
		return fmt.Errorf("转移账本归属：%w", err)
	}
	return nil
}

// SharedLedgerMember 是 ledger_members 的一行。
type SharedLedgerMember struct {
	LedgerID  string
	UserID    string
	Role      string
	InvitedBy *string
	JoinedAt  time.Time
}

func scanSharedLedgerMember(row rowScanner) (*SharedLedgerMember, error) {
	var (
		m         SharedLedgerMember
		invitedBy sql.NullString
		joined    string
	)
	err := row.Scan(&m.LedgerID, &m.UserID, &m.Role, &invitedBy, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读账本成员：%w", err)
	}
	m.InvitedBy = ptrFromNull(invitedBy)
	if m.JoinedAt, err = ParseTime(joined); err != nil {
		return nil, fmt.Errorf("解析成员加入时间：%w", err)
	}
	return &m, nil
}

const sharedLedgerMemberColumns = `ledger_id, user_id, role, invited_by, joined_at`

// SharedLedgerMemberTx 读取账本内的指定成员行；不存在返回 nil。
func SharedLedgerMemberTx(ctx context.Context, tx *sql.Tx, ledgerID, userID string) (*SharedLedgerMember, error) {
	return scanSharedLedgerMember(tx.QueryRowContext(ctx,
		`SELECT `+sharedLedgerMemberColumns+` FROM ledger_members WHERE ledger_id = ? AND user_id = ?`,
		ledgerID, userID))
}

// SharedLedgerMembersTx 列出账本全部成员，按 joined_at ASC（与上游一致，不额外排序）。
func SharedLedgerMembersTx(ctx context.Context, tx *sql.Tx, ledgerID string) ([]SharedLedgerMember, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+sharedLedgerMemberColumns+` FROM ledger_members WHERE ledger_id = ? ORDER BY joined_at ASC`, ledgerID)
	if err != nil {
		return nil, fmt.Errorf("列账本成员：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SharedLedgerMember, 0)
	for rows.Next() {
		m, err := scanSharedLedgerMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读账本成员列表：%w", err)
	}
	return out, nil
}

// SharedLedgerMemberUserIDsTx 返回账本全部成员 user_id，供 WS fan-out 使用。
func SharedLedgerMemberUserIDsTx(ctx context.Context, tx *sql.Tx, ledgerID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT user_id FROM ledger_members WHERE ledger_id = ? ORDER BY joined_at ASC`, ledgerID)
	if err != nil {
		return nil, fmt.Errorf("列账本成员 id：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("读账本成员 id：%w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读账本成员 id 列表：%w", err)
	}
	return out, nil
}

// SharedLedgerMemberCountTx 返回账本成员数。
func SharedLedgerMemberCountTx(ctx context.Context, tx *sql.Tx, ledgerID string) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_members WHERE ledger_id = ?`, ledgerID).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计账本成员：%w", err)
	}
	return n, nil
}

// SharedLedgerOwnerCountTx 返回账本 owner 行数。
func SharedLedgerOwnerCountTx(ctx context.Context, tx *sql.Tx, ledgerID string) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ledger_members WHERE ledger_id = ? AND role = 'owner'`, ledgerID).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计账本 owner：%w", err)
	}
	return n, nil
}

// InsertSharedLedgerMemberTx 写入成员行。
func InsertSharedLedgerMemberTx(ctx context.Context, tx *sql.Tx, m *SharedLedgerMember) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ledger_members(ledger_id, user_id, role, invited_by, joined_at) VALUES (?, ?, ?, ?, ?)`,
		m.LedgerID, m.UserID, m.Role, nullableText(m.InvitedBy), FormatTime(m.JoinedAt)); err != nil {
		return fmt.Errorf("写入账本成员：%w", err)
	}
	return nil
}

// UpdateSharedLedgerMemberRoleTx 更新成员角色；行不存在返回 false。
func UpdateSharedLedgerMemberRoleTx(ctx context.Context, tx *sql.Tx, ledgerID, userID, role string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE ledger_members SET role = ? WHERE ledger_id = ? AND user_id = ?`,
		role, ledgerID, userID)
	if err != nil {
		return false, fmt.Errorf("更新成员角色：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteSharedLedgerMemberTx 删除成员行；行不存在返回 false。
func DeleteSharedLedgerMemberTx(ctx context.Context, tx *sql.Tx, ledgerID, userID string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM ledger_members WHERE ledger_id = ? AND user_id = ?`, ledgerID, userID)
	if err != nil {
		return false, fmt.Errorf("删除账本成员：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SharedUserInfo 是成员/统计展示所需的账号与资料字段。
// 用户行不存在时返回 nil；资料行缺失时对应字段为 nil/0。
type SharedUserInfo struct {
	Email         *string
	DisplayName   *string
	AvatarFileID  *string
	AvatarVersion int
}

// SharedUserInfoTx 读取用户的邮箱与资料展示字段。
func SharedUserInfoTx(ctx context.Context, tx *sql.Tx, userID string) (*SharedUserInfo, error) {
	var (
		email, displayName, avatarFileID sql.NullString
		avatarVersion                    sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT u.email, p.display_name, p.avatar_file_id, COALESCE(p.avatar_version, 0)
		FROM users u
		LEFT JOIN user_profiles p ON p.user_id = u.id
		WHERE u.id = ?`, userID).
		Scan(&email, &displayName, &avatarFileID, &avatarVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读用户展示信息 %q：%w", userID, err)
	}
	out := &SharedUserInfo{
		Email:         ptrFromNull(email),
		DisplayName:   ptrFromNull(displayName),
		AvatarFileID:  ptrFromNull(avatarFileID),
		AvatarVersion: int(avatarVersion.Int64),
	}
	return out, nil
}

// SharedLedgerInvite 是 ledger_invites 的一行。
type SharedLedgerInvite struct {
	Code       string
	LedgerID   string
	InvitedBy  string
	TargetRole string
	ExpiresAt  time.Time
	UsedAt     *time.Time
	UsedBy     *string
	CreatedAt  time.Time
}

func scanSharedLedgerInvite(row rowScanner) (*SharedLedgerInvite, error) {
	var (
		inv              SharedLedgerInvite
		expires, created string
		usedAt, usedBy   sql.NullString
	)
	err := row.Scan(&inv.Code, &inv.LedgerID, &inv.InvitedBy, &inv.TargetRole,
		&expires, &usedAt, &usedBy, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读账本邀请：%w", err)
	}
	if inv.ExpiresAt, err = ParseTime(expires); err != nil {
		return nil, fmt.Errorf("解析邀请过期时间：%w", err)
	}
	if inv.CreatedAt, err = ParseTime(created); err != nil {
		return nil, fmt.Errorf("解析邀请创建时间：%w", err)
	}
	if inv.UsedAt, err = timePtr(usedAt); err != nil {
		return nil, fmt.Errorf("解析邀请使用时间：%w", err)
	}
	inv.UsedBy = ptrFromNull(usedBy)
	return &inv, nil
}

const sharedLedgerInviteColumns = `code, ledger_id, invited_by, target_role, expires_at, used_at, used_by, created_at`

// SharedLedgerInviteByCodeTx 按邀请码读取任意状态的邀请（含过期/已用）。
func SharedLedgerInviteByCodeTx(ctx context.Context, tx *sql.Tx, code string) (*SharedLedgerInvite, error) {
	return scanSharedLedgerInvite(tx.QueryRowContext(ctx,
		`SELECT `+sharedLedgerInviteColumns+` FROM ledger_invites WHERE code = ?`, code))
}

// SharedActiveLedgerInviteByCodeTx 读取未使用且未过期的邀请。
func SharedActiveLedgerInviteByCodeTx(ctx context.Context, tx *sql.Tx, code string, now time.Time) (*SharedLedgerInvite, error) {
	return scanSharedLedgerInvite(tx.QueryRowContext(ctx,
		`SELECT `+sharedLedgerInviteColumns+` FROM ledger_invites
		WHERE code = ? AND used_at IS NULL AND expires_at > ?`, code, FormatTime(now)))
}

// SharedActiveLedgerInvitesTx 列出账本未使用且未过期的邀请，最新创建在前。
func SharedActiveLedgerInvitesTx(ctx context.Context, tx *sql.Tx, ledgerID string, now time.Time) ([]SharedLedgerInvite, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+sharedLedgerInviteColumns+` FROM ledger_invites
		WHERE ledger_id = ? AND used_at IS NULL AND expires_at > ?
		ORDER BY created_at DESC`, ledgerID, FormatTime(now))
	if err != nil {
		return nil, fmt.Errorf("列账本邀请：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SharedLedgerInvite, 0)
	for rows.Next() {
		inv, err := scanSharedLedgerInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读账本邀请列表：%w", err)
	}
	return out, nil
}

// SharedActiveLedgerInviteCountTx 统计账本当前 active 邀请数。
func SharedActiveLedgerInviteCountTx(ctx context.Context, tx *sql.Tx, ledgerID string, now time.Time) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ledger_invites WHERE ledger_id = ? AND used_at IS NULL AND expires_at > ?`,
		ledgerID, FormatTime(now)).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计 active 邀请：%w", err)
	}
	return n, nil
}

// SharedInviteCodeExistsTx 判断邀请码是否已占用；邀请码是全局主键，不按账本过滤。
func SharedInviteCodeExistsTx(ctx context.Context, tx *sql.Tx, code string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM ledger_invites WHERE code = ?`, code).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查邀请码占用：%w", err)
	}
	return true, nil
}

// InsertSharedLedgerInviteTx 写入邀请行。
func InsertSharedLedgerInviteTx(ctx context.Context, tx *sql.Tx, inv *SharedLedgerInvite) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ledger_invites(code, ledger_id, invited_by, target_role, expires_at, used_at, used_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		inv.Code, inv.LedgerID, inv.InvitedBy, inv.TargetRole, FormatTime(inv.ExpiresAt),
		nullableTime(inv.UsedAt), nullableText(inv.UsedBy), FormatTime(inv.CreatedAt)); err != nil {
		return fmt.Errorf("写入邀请：%w", err)
	}
	return nil
}

// MarkSharedLedgerInviteUsedTx 把未使用的邀请标记为已使用；已被抢先用掉返回 false。
func MarkSharedLedgerInviteUsedTx(ctx context.Context, tx *sql.Tx, code, userID string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE ledger_invites SET used_at = ?, used_by = ? WHERE code = ? AND used_at IS NULL`,
		FormatTime(now), userID, code)
	if err != nil {
		return false, fmt.Errorf("标记邀请已用：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RevokeSharedLedgerInviteTx 把账本内指定邀请的 expires_at 置为 now（不物理删除）。
func RevokeSharedLedgerInviteTx(ctx context.Context, tx *sql.Tx, ledgerID, code string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE ledger_invites SET expires_at = ? WHERE code = ? AND ledger_id = ?`,
		FormatTime(now), code, ledgerID)
	if err != nil {
		return false, fmt.Errorf("撤销邀请：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SharedCategoryRow / SharedAccountRow / SharedTagRow 对应 user-* 全局投影。
type SharedCategoryRow struct {
	SyncID          string
	Name            *string
	Kind            *string
	Icon            *string
	IconType        *string
	IconCloudFileID *string
	IconCloudSHA256 *string
	SortOrder       *int
	Level           *int
	ParentName      *string
	ParentSyncID    *string
}

// SharedAccountRow 是共享资源查询返回的账户行。
type SharedAccountRow struct {
	SyncID           string
	Name             *string
	AccountType      *string
	Currency         *string
	InitialBalance   *float64
	Note             *string
	CreditLimit      *float64
	BillingDay       *int
	PaymentDueDay    *int
	BillingDayRule   *string
	BankName         *string
	CardLastFour     *string
	Hidden           bool
	ExcludeFromTotal bool
}

// SharedTagRow 是共享资源查询返回的标签行。
type SharedTagRow struct {
	SyncID string
	Name   *string
	Color  *string
}

func nullInt64Ptr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func nullFloat64Ptr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

// SharedCategoriesTx 读取用户全部全局分类，sort_order ASC NULLS LAST。
func SharedCategoriesTx(ctx context.Context, tx *sql.Tx, userID string) ([]SharedCategoryRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, kind, icon, icon_type, icon_cloud_file_id, icon_cloud_sha256,
			sort_order, level, parent_name, parent_sync_id
		FROM user_category_projection
		WHERE user_id = ?
		ORDER BY sort_order ASC NULLS LAST`, userID)
	if err != nil {
		return nil, fmt.Errorf("列共享分类：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SharedCategoryRow, 0)
	for rows.Next() {
		var (
			c                                                                SharedCategoryRow
			name, kind, icon, iconType, cloudID, cloudSHA, parentName, parID sql.NullString
			sortOrder, level                                                 sql.NullInt64
		)
		if err := rows.Scan(&c.SyncID, &name, &kind, &icon, &iconType, &cloudID, &cloudSHA,
			&sortOrder, &level, &parentName, &parID); err != nil {
			return nil, fmt.Errorf("读共享分类行：%w", err)
		}
		c.Name, c.Kind, c.Icon, c.IconType = ptrFromNull(name), ptrFromNull(kind), ptrFromNull(icon), ptrFromNull(iconType)
		c.IconCloudFileID, c.IconCloudSHA256 = ptrFromNull(cloudID), ptrFromNull(cloudSHA)
		c.SortOrder, c.Level = nullInt64Ptr(sortOrder), nullInt64Ptr(level)
		c.ParentName, c.ParentSyncID = ptrFromNull(parentName), ptrFromNull(parID)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读共享分类列表：%w", err)
	}
	return out, nil
}

// SharedAccountsTx 读取用户全部全局账户（含 hidden / exclude_from_total；
// 是否向非 owner 隐藏或脱敏由上层按角色处理）。
func SharedAccountsTx(ctx context.Context, tx *sql.Tx, userID string) ([]SharedAccountRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, account_type, currency, initial_balance, note, credit_limit,
			billing_day, payment_due_day, billing_day_rule, bank_name, card_last_four,
			hidden, exclude_from_total
		FROM user_account_projection
		WHERE user_id = ?`, userID)
	if err != nil {
		return nil, fmt.Errorf("列共享账户：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SharedAccountRow, 0)
	for rows.Next() {
		var (
			a                                                      SharedAccountRow
			name, acctType, currency, note, bankName, cardLastFour sql.NullString
			billingDayRule                                         sql.NullString
			initial, credit                                        sql.NullFloat64
			billingDay, dueDay                                     sql.NullInt64
			hidden, excludeFromTotal                               int64
		)
		if err := rows.Scan(&a.SyncID, &name, &acctType, &currency, &initial, &note, &credit,
			&billingDay, &dueDay, &billingDayRule, &bankName, &cardLastFour, &hidden, &excludeFromTotal); err != nil {
			return nil, fmt.Errorf("读共享账户行：%w", err)
		}
		a.Name, a.AccountType, a.Currency = ptrFromNull(name), ptrFromNull(acctType), ptrFromNull(currency)
		a.InitialBalance, a.Note, a.CreditLimit = nullFloat64Ptr(initial), ptrFromNull(note), nullFloat64Ptr(credit)
		a.BillingDay, a.PaymentDueDay = nullInt64Ptr(billingDay), nullInt64Ptr(dueDay)
		a.BillingDayRule = ptrFromNull(billingDayRule)
		a.BankName, a.CardLastFour = ptrFromNull(bankName), ptrFromNull(cardLastFour)
		a.Hidden, a.ExcludeFromTotal = hidden != 0, excludeFromTotal != 0
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读共享账户列表：%w", err)
	}
	return out, nil
}

// SharedTagsTx 读取用户全部全局标签。
func SharedTagsTx(ctx context.Context, tx *sql.Tx, userID string) ([]SharedTagRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, color FROM user_tag_projection WHERE user_id = ?`, userID)
	if err != nil {
		return nil, fmt.Errorf("列共享标签：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SharedTagRow, 0)
	for rows.Next() {
		var (
			t          SharedTagRow
			name, colr sql.NullString
		)
		if err := rows.Scan(&t.SyncID, &name, &colr); err != nil {
			return nil, fmt.Errorf("读共享标签行：%w", err)
		}
		t.Name, t.Color = ptrFromNull(name), ptrFromNull(colr)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读共享标签列表：%w", err)
	}
	return out, nil
}

// SharedMemberStatAggregate 是单个创建者的本期聚合。
type SharedMemberStatAggregate struct {
	IncomeTotal  float64
	ExpenseTotal float64
	TxCount      int
}

// SharedMemberStatsAggregateTx 按 created_by_user_id 聚合账本本期收支。
// 跳过 transfer、仅统计 income/expense、排除 exclude_from_stats、
// 金额取 COALESCE(native_amount, amount)；start/end 为 nil 表示无界，
// happened_at 比较用落盘时间格式（UTC 文本同格式可字典序比较）。
func SharedMemberStatsAggregateTx(
	ctx context.Context, tx *sql.Tx, ledgerID string, start, end *time.Time,
) (map[string]SharedMemberStatAggregate, error) {
	var q strings.Builder
	q.WriteString(`SELECT created_by_user_id,
		COALESCE(SUM(CASE WHEN tx_type = 'income' THEN COALESCE(native_amount, amount) ELSE 0.0 END), 0.0),
		COALESCE(SUM(CASE WHEN tx_type = 'expense' THEN COALESCE(native_amount, amount) ELSE 0.0 END), 0.0),
		COUNT(*)
		FROM read_tx_projection
		WHERE ledger_id = ?
		  AND tx_type IN ('income', 'expense')
		  AND created_by_user_id IS NOT NULL
		  AND exclude_from_stats = 0`)
	args := []any{ledgerID}
	if start != nil {
		q.WriteString(` AND happened_at >= ?`)
		args = append(args, FormatTime(*start))
	}
	if end != nil {
		q.WriteString(` AND happened_at < ?`)
		args = append(args, FormatTime(*end))
	}
	q.WriteString(` GROUP BY created_by_user_id`)
	rows, err := tx.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("聚合成员统计：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]SharedMemberStatAggregate)
	for rows.Next() {
		var (
			uid string
			agg SharedMemberStatAggregate
		)
		if err := rows.Scan(&uid, &agg.IncomeTotal, &agg.ExpenseTotal, &agg.TxCount); err != nil {
			return nil, fmt.Errorf("读成员统计行：%w", err)
		}
		out[uid] = agg
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读成员统计聚合：%w", err)
	}
	return out, nil
}
