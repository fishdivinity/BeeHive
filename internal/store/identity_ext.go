package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RecoveryCode 是 2FA 一次性恢复码的持久化形态；只存哈希，明文仅生成时返回。
type RecoveryCode struct {
	ID        int64
	UserID    string
	CodeHash  string
	UsedAt    *time.Time
	CreatedAt time.Time
}

// PersonalAccessToken 是 PAT 的持久化形态。明文不入库，只存 SHA-256 摘要与前缀。
type PersonalAccessToken struct {
	ID         string
	UserID     string
	Name       string
	TokenHash  string
	Prefix     string
	ScopesJSON string
	ExpiresAt  *time.Time
	LastUsedAt *time.Time
	LastUsedIP *string
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

// ReplaceRecoveryCodesTx 清空用户旧恢复码并写入一批新哈希，调用方与启用/重生成在同一事务。
func ReplaceRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID string, hashes []string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("清理恢复码：%w", err)
	}
	for _, hash := range hashes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes(user_id, code_hash, created_at)
			VALUES (?, ?, ?)`, userID, hash, textTime(now)); err != nil {
			return fmt.Errorf("写入恢复码：%w", err)
		}
	}
	return nil
}

// DeleteRecoveryCodesTx 删除用户全部恢复码。
func DeleteRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("清理恢复码：%w", err)
	}
	return nil
}

// ListUnusedRecoveryCodesTx 读取用户尚未使用的恢复码，供常数时间比对。
func ListUnusedRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID string) ([]RecoveryCode, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, user_id, code_hash, used_at, created_at
		FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID)
	if err != nil {
		return nil, fmt.Errorf("读取恢复码：%w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []RecoveryCode
	for rows.Next() {
		var (
			rc      RecoveryCode
			usedRaw sql.NullString
			created string
		)
		if err := rows.Scan(&rc.ID, &rc.UserID, &rc.CodeHash, &usedRaw, &created); err != nil {
			return nil, fmt.Errorf("读取恢复码：%w", err)
		}
		if rc.UsedAt, err = timePtr(usedRaw); err != nil {
			return nil, fmt.Errorf("解析恢复码使用时间：%w", err)
		}
		rc.CreatedAt, err = ParseTime(created)
		if err != nil {
			return nil, fmt.Errorf("解析恢复码创建时间：%w", err)
		}
		out = append(out, rc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取恢复码：%w", err)
	}
	return out, nil
}

// MarkRecoveryCodeUsedTx 标记单条恢复码已消费；只在首次消费时更新。
func MarkRecoveryCodeUsedTx(ctx context.Context, tx *sql.Tx, id int64, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE recovery_codes SET used_at = ?
		WHERE id = ? AND used_at IS NULL`, textTime(now), id)
	if err != nil {
		return false, fmt.Errorf("消费恢复码：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// InsertPATTx 写入新建的 PAT 行。
func InsertPATTx(ctx context.Context, tx *sql.Tx, pat *PersonalAccessToken) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO personal_access_tokens(
		id, user_id, name, token_hash, prefix, scopes_json, expires_at,
		last_used_at, last_used_ip, revoked_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pat.ID, pat.UserID, pat.Name, pat.TokenHash, pat.Prefix, pat.ScopesJSON,
		nullableTime(pat.ExpiresAt), nullableTime(pat.LastUsedAt), nullableText(pat.LastUsedIP),
		nullableTime(pat.RevokedAt), textTime(pat.CreatedAt))
	if err != nil {
		return fmt.Errorf("写入 PAT：%w", err)
	}
	return nil
}

const patColumns = `id, user_id, name, token_hash, prefix, scopes_json, expires_at,
	last_used_at, last_used_ip, revoked_at, created_at`

func scanPAT(row rowScanner) (*PersonalAccessToken, error) {
	var (
		pat                                 PersonalAccessToken
		expires, lastUsed, revoked, created sql.NullString
		lastIP                              sql.NullString
	)
	err := row.Scan(&pat.ID, &pat.UserID, &pat.Name, &pat.TokenHash, &pat.Prefix,
		&pat.ScopesJSON, &expires, &lastUsed, &lastIP, &revoked, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读 PAT：%w", err)
	}
	if pat.ExpiresAt, err = parseNullableTime(expires); err != nil {
		return nil, fmt.Errorf("解析 PAT 过期时间：%w", err)
	}
	if pat.LastUsedAt, err = parseNullableTime(lastUsed); err != nil {
		return nil, fmt.Errorf("解析 PAT 最近使用时间：%w", err)
	}
	if pat.RevokedAt, err = parseNullableTime(revoked); err != nil {
		return nil, fmt.Errorf("解析 PAT 撤销时间：%w", err)
	}
	pat.LastUsedIP = ptrFromNull(lastIP)
	pat.CreatedAt, err = ParseTime(created.String)
	if err != nil {
		return nil, fmt.Errorf("解析 PAT 创建时间：%w", err)
	}
	return &pat, nil
}

func parseNullableTime(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	t, err := ParseTime(raw.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// PATByIDTx 按 id + user_id 读取 PAT，含已撤销行，供用户隔离的编辑/删除使用。
func PATByIDTx(ctx context.Context, tx *sql.Tx, userID, id string) (*PersonalAccessToken, error) {
	return scanPAT(tx.QueryRowContext(ctx, `SELECT `+patColumns+`
		FROM personal_access_tokens WHERE id = ? AND user_id = ?`, id, userID))
}

// PATByHash 按 token 哈希读取 PAT（供 MCP 鉴权路径使用）。
func (s *Store) PATByHash(ctx context.Context, tokenHash string) (*PersonalAccessToken, error) {
	return scanPAT(s.ReadDB().QueryRowContext(ctx, `SELECT `+patColumns+`
		FROM personal_access_tokens WHERE token_hash = ?`, tokenHash))
}

// ListPATs 返回用户全部 PAT（含已撤销），按创建时间倒序。
func (s *Store) ListPATs(ctx context.Context, userID string) ([]PersonalAccessToken, error) {
	rows, err := s.ReadDB().QueryContext(ctx, `SELECT `+patColumns+`
		FROM personal_access_tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("列 PAT：%w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PersonalAccessToken
	for rows.Next() {
		pat, err := scanPAT(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读 PAT 列表：%w", err)
	}
	return out, nil
}

// UpdatePATTx 更新 PAT 的 name 与 scopes_json；行必须属于该用户。
func UpdatePATTx(ctx context.Context, tx *sql.Tx, userID, id, name, scopesJSON string) error {
	res, err := tx.ExecContext(ctx, `UPDATE personal_access_tokens SET name = ?, scopes_json = ?
		WHERE id = ? AND user_id = ?`, name, scopesJSON, id, userID)
	if err != nil {
		return fmt.Errorf("更新 PAT：%w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeletePATTx 物理删除用户自己的 PAT 行；不存在或属于别人时返回 false。
func DeletePATTx(ctx context.Context, tx *sql.Tx, userID, id string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM personal_access_tokens WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return false, fmt.Errorf("删除 PAT：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdatePATLastUsed 刷新 PAT 最近使用时间与 IP（供 MCP 鉴权路径节流调用）。
func (s *Store) UpdatePATLastUsed(ctx context.Context, id string, at time.Time, ip *string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE personal_access_tokens SET last_used_at = ?, last_used_ip = ?
		WHERE id = ?`, textTime(at), nullableText(ip), id)
	if err != nil {
		return fmt.Errorf("更新 PAT 最近使用：%w", err)
	}
	return nil
}

// SetDeviceAppVersionTx 把请求头里的客户端版本写入指定用户设备；不存在或不属于该用户返回 false。
func SetDeviceAppVersionTx(ctx context.Context, tx *sql.Tx, userID, deviceID, version string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE devices SET app_version = ? WHERE id = ? AND user_id = ?`,
		version, deviceID, userID)
	if err != nil {
		return false, fmt.Errorf("更新设备版本：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetDeviceAppVersion 是独立事务版本，供已鉴权中间件刷新设备版本。
func (s *Store) SetDeviceAppVersion(ctx context.Context, userID, deviceID, version string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET app_version = ? WHERE id = ? AND user_id = ?`,
		version, deviceID, userID)
	if err != nil {
		return false, fmt.Errorf("更新设备版本：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeviceByID 读取用户自己的设备（含已撤销状态）。
func (s *Store) DeviceByID(ctx context.Context, userID, deviceID string) (*Device, error) {
	return scanDevice(s.ReadDB().QueryRowContext(ctx, `SELECT id, user_id, name, platform, app_version,
		os_version, device_model, last_ip, last_seen_at, revoked_at, created_at
		FROM devices WHERE id = ? AND user_id = ?`, deviceID, userID))
}

// UserByEmailTx 在事务里按邮箱读取用户，供注册查重与事务内创建串行化。
func UserByEmailTx(ctx context.Context, tx *sql.Tx, email string) (*User, error) {
	u, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE email = ?`, email))
	if err != nil {
		return nil, fmt.Errorf("按邮箱读用户：%w", err)
	}
	return u, nil
}

// TouchDevice 刷新用户设备的最近活跃时间/IP（常规已鉴权请求的 X-Device-ID 路径）。
func (s *Store) TouchDevice(ctx context.Context, userID, deviceID string, at time.Time, ip *string) (bool, error) {
	query := `UPDATE devices SET last_seen_at = ?`
	args := []any{textTime(at)}
	if ip != nil {
		query += `, last_ip = ?`
		args = append(args, *ip)
	}
	query += ` WHERE id = ? AND user_id = ?`
	args = append(args, deviceID, userID)
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("更新设备活跃时间：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
