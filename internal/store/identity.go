package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// User 是认证需要的账号投影。密码哈希只在本包与认证层使用，不能进入响应。
type User struct {
	ID                  string
	Email               string
	PasswordHash        string
	IsAdmin             bool
	IsEnabled           bool
	CreatedAt           time.Time
	TOTPSecretEncrypted *string
	TOTPEnabled         bool
	TOTPEnabledAt       *time.Time
}

// Device 是一次登录会话绑定的设备。ID 全局唯一，不能只按 user_id 查。
type Device struct {
	ID          string
	UserID      string
	Name        string
	Platform    string
	AppVersion  *string
	OSVersion   *string
	DeviceModel *string
	LastIP      *string
	LastSeenAt  time.Time
	RevokedAt   *time.Time
	CreatedAt   time.Time
}

// UpsertDeviceInput 是登录时客户端能提供的设备字段。
type UpsertDeviceInput struct {
	ID          *string
	Name        *string
	Platform    *string
	AppVersion  *string
	OSVersion   *string
	DeviceModel *string
	LastIP      *string
}

// RefreshToken 的明文不入库，只有 SHA-256 十六进制摘要。
type RefreshToken struct {
	ID        string
	UserID    string
	DeviceID  *string
	TokenHash string
	ExpiresAt time.Time
	RevokedAt *time.Time
	CreatedAt time.Time
}

func textTime(t time.Time) string { return FormatTime(t) }
func timePtr(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	t, err := ParseTime(raw.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

type rowScanner interface{ Scan(dest ...any) error }

func scanUser(row rowScanner) (*User, error) {
	var (
		u         User
		admin, en int
		totpOn    int
		created   string
		secret    sql.NullString
		enabledAt sql.NullString
	)
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &admin, &en, &created,
		&secret, &totpOn, &enabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读用户：%w", err)
	}
	u.IsAdmin = admin != 0
	u.IsEnabled = en != 0
	u.TOTPEnabled = totpOn != 0
	parsed, err := ParseTime(created)
	if err != nil {
		return nil, fmt.Errorf("解析用户创建时间：%w", err)
	}
	u.CreatedAt = parsed
	if secret.Valid {
		v := secret.String
		u.TOTPSecretEncrypted = &v
	}
	if u.TOTPEnabledAt, err = timePtr(enabledAt); err != nil {
		return nil, fmt.Errorf("解析用户两步验证启用时间：%w", err)
	}
	return &u, nil
}

const userColumns = `id, email, password_hash, is_admin, is_enabled, created_at,
	totp_secret_encrypted, totp_enabled, totp_enabled_at`

// HasAnyUser 判断 users 表里是否已有任意账号。
// 首个管理员初始化只在空库时执行：已有普通账号也不能被环境变量追加管理员。
func (s *Store) HasAnyUser(ctx context.Context) (bool, error) {
	return hasAnyUser(ctx, s.ReadDB())
}

// HasAnyUserTx 在调用方事务里复查空库，避免并发启动时各自建出一个管理员。
func HasAnyUserTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	return hasAnyUser(ctx, tx)
}

func hasAnyUser(ctx context.Context, q queryer) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM users LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("检查用户是否存在：%w", err)
	}
	return true, nil
}

// UserByEmail 按已规范化的小写邮箱读取用户。
func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	u, err := scanUser(s.ReadDB().QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE email = ?`, email))
	if err != nil {
		return nil, fmt.Errorf("按邮箱读用户：%w", err)
	}
	return u, nil
}

// UserByID 按主键读取用户。
func (s *Store) UserByID(ctx context.Context, id string) (*User, error) {
	u, err := scanUser(s.ReadDB().QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("按 id 读用户：%w", err)
	}
	return u, nil
}

// UserByIDTx 在调用方事务里读用户。连接池只有一个连接，事务内必须走这个版本。
func UserByIDTx(ctx context.Context, tx *sql.Tx, id string) (*User, error) {
	u, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("按 id 读用户：%w", err)
	}
	return u, nil
}

// InsertUserTx 写入新账号。ID、密码哈希与时间由调用方生成，方便测试固定向量。
func InsertUserTx(ctx context.Context, tx *sql.Tx, u *User) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO users(`+userColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Email, u.PasswordHash, boolInt(u.IsAdmin), boolInt(u.IsEnabled), textTime(u.CreatedAt),
		nullableText(u.TOTPSecretEncrypted), boolInt(u.TOTPEnabled), nullableTime(u.TOTPEnabledAt))
	if err != nil {
		return fmt.Errorf("创建用户：%w", err)
	}
	return nil
}

// UpdateUserTx 保存认证与两步验证字段。调用方必须先在事务里读到完整 User，避免丢字段。
func UpdateUserTx(ctx context.Context, tx *sql.Tx, u *User) error {
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, totp_secret_encrypted = ?,
		totp_enabled = ?, totp_enabled_at = ? WHERE id = ?`,
		u.PasswordHash, nullableText(u.TOTPSecretEncrypted), boolInt(u.TOTPEnabled),
		nullableTime(u.TOTPEnabledAt), u.ID)
	if err != nil {
		return fmt.Errorf("更新用户安全字段：%w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("更新用户 %s：%w", u.ID, sql.ErrNoRows)
	}
	return nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nullableText(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableTime(v *time.Time) any {
	if v == nil {
		return nil
	}
	return textTime(*v)
}

func scanDevice(row rowScanner) (*Device, error) {
	var (
		d                                    Device
		appVersion, osVersion, model, lastIP sql.NullString
		lastSeen, created                    string
		revokedRaw                           sql.NullString
	)
	err := row.Scan(&d.ID, &d.UserID, &d.Name, &d.Platform, &appVersion, &osVersion,
		&model, &lastIP, &lastSeen, &revokedRaw, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读设备：%w", err)
	}
	d.AppVersion, d.OSVersion, d.DeviceModel, d.LastIP = ptrFromNull(appVersion), ptrFromNull(osVersion), ptrFromNull(model), ptrFromNull(lastIP)
	d.LastSeenAt, err = ParseTime(lastSeen)
	if err != nil {
		return nil, fmt.Errorf("解析设备活跃时间：%w", err)
	}
	d.CreatedAt, err = ParseTime(created)
	if err != nil {
		return nil, fmt.Errorf("解析设备创建时间：%w", err)
	}
	if d.RevokedAt, err = timePtr(revokedRaw); err != nil {
		return nil, fmt.Errorf("解析设备撤销时间：%w", err)
	}
	return &d, nil
}

func ptrFromNull(raw sql.NullString) *string {
	if !raw.Valid {
		return nil
	}
	v := raw.String
	return &v
}

// GetDeviceTx 读设备，包含已撤销的行；外部渠道不需要直接用它。
func GetDeviceTx(ctx context.Context, tx *sql.Tx, id string) (*Device, error) {
	d, err := scanDevice(tx.QueryRowContext(ctx, `SELECT id, user_id, name, platform, app_version,
		os_version, device_model, last_ip, last_seen_at, revoked_at, created_at
		FROM devices WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	return d, nil
}

// UpsertDeviceTx 按上游语义合并登录设备：跨用户的同 id 冲突必须换新 uuid，不能覆盖别人设备。
func UpsertDeviceTx(ctx context.Context, tx *sql.Tx, userID string, in UpsertDeviceInput, now time.Time) (*Device, error) {
	requested := ""
	if in.ID != nil {
		requested = *in.ID
	}
	var existing *Device
	if requested != "" {
		var err error
		existing, err = GetDeviceTx(ctx, tx, requested)
		if err != nil {
			return nil, err
		}
	}
	if existing != nil && existing.UserID != userID {
		existing = nil
		requested = ""
	}
	if existing == nil {
		id := requested
		if id == "" {
			id = uuid.NewString()
		}
		name, platform := "Unknown Device", "unknown"
		if in.Name != nil && *in.Name != "" {
			name = *in.Name
		}
		if in.Platform != nil && *in.Platform != "" {
			platform = *in.Platform
		}
		d := &Device{
			ID: id, UserID: userID, Name: name, Platform: platform,
			AppVersion: in.AppVersion, OSVersion: in.OSVersion, DeviceModel: in.DeviceModel,
			LastIP: in.LastIP, LastSeenAt: now, CreatedAt: now,
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id, user_id, name, platform,
			app_version, os_version, device_model, last_ip, last_seen_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.UserID, d.Name, d.Platform, nullableText(d.AppVersion), nullableText(d.OSVersion),
			nullableText(d.DeviceModel), nullableText(d.LastIP), textTime(d.LastSeenAt), textTime(d.CreatedAt)); err != nil {
			return nil, fmt.Errorf("创建设备：%w", err)
		}
		return d, nil
	}
	if in.Name != nil && *in.Name != "" {
		existing.Name = *in.Name
	}
	if in.Platform != nil && *in.Platform != "" {
		existing.Platform = *in.Platform
	}
	if in.AppVersion != nil {
		existing.AppVersion = in.AppVersion
	}
	if in.OSVersion != nil {
		existing.OSVersion = in.OSVersion
	}
	if in.DeviceModel != nil {
		existing.DeviceModel = in.DeviceModel
	}
	if in.LastIP != nil {
		existing.LastIP = in.LastIP
	}
	existing.LastSeenAt = now
	existing.RevokedAt = nil
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET name = ?, platform = ?, app_version = ?,
		os_version = ?, device_model = ?, last_ip = ?, last_seen_at = ?, revoked_at = NULL WHERE id = ?`,
		existing.Name, existing.Platform, nullableText(existing.AppVersion), nullableText(existing.OSVersion),
		nullableText(existing.DeviceModel), nullableText(existing.LastIP), textTime(existing.LastSeenAt), existing.ID); err != nil {
		return nil, fmt.Errorf("更新设备：%w", err)
	}
	return existing, nil
}

// ListDevices 返回用户未撤销且活跃窗口内的设备。activeWithinDays=0 表示不筛活跃时间。
func (s *Store) ListDevices(ctx context.Context, userID string, activeWithinDays int, now time.Time) ([]Device, error) {
	query := `SELECT id, user_id, name, platform, app_version, os_version, device_model,
		last_ip, last_seen_at, revoked_at, created_at FROM devices
		WHERE user_id = ? AND revoked_at IS NULL`
	args := []any{userID}
	if activeWithinDays > 0 {
		query += ` AND last_seen_at >= ?`
		args = append(args, textTime(now.Add(-time.Duration(activeWithinDays)*24*time.Hour)))
	}
	query += ` ORDER BY last_seen_at DESC`
	rows, err := s.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("列设备：%w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读设备列表：%w", err)
	}
	return out, nil
}

// RevokeDeviceTx 同时撤销设备与它未撤销的刷新令牌；不存在或不属于该用户时返回 false。
func RevokeDeviceTx(ctx context.Context, tx *sql.Tx, userID, deviceID string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE devices SET revoked_at = ? WHERE id = ? AND user_id = ?`,
		textTime(now), deviceID, userID)
	if err != nil {
		return false, fmt.Errorf("撤销设备：%w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE refresh_tokens SET revoked_at = ?
		WHERE user_id = ? AND device_id = ? AND revoked_at IS NULL`, textTime(now), userID, deviceID); err != nil {
		return false, fmt.Errorf("撤销设备的刷新令牌：%w", err)
	}
	return true, nil
}

// InsertRefreshTokenTx 写入刷新令牌摘要。
func InsertRefreshTokenTx(ctx context.Context, tx *sql.Tx, rt *RefreshToken) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO refresh_tokens(id, user_id, device_id, token_hash,
		expires_at, revoked_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rt.ID, rt.UserID, nullableText(rt.DeviceID), rt.TokenHash, textTime(rt.ExpiresAt),
		nullableTime(rt.RevokedAt), textTime(rt.CreatedAt))
	if err != nil {
		return fmt.Errorf("写入刷新令牌：%w", err)
	}
	return nil
}

func scanRefreshToken(row rowScanner) (*RefreshToken, error) {
	var (
		rt               RefreshToken
		deviceID, revoke sql.NullString
		expires, created string
	)
	err := row.Scan(&rt.ID, &rt.UserID, &deviceID, &rt.TokenHash, &expires, &revoke, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读刷新令牌：%w", err)
	}
	rt.DeviceID = ptrFromNull(deviceID)
	rt.ExpiresAt, err = ParseTime(expires)
	if err != nil {
		return nil, fmt.Errorf("解析刷新令牌过期时间：%w", err)
	}
	rt.CreatedAt, err = ParseTime(created)
	if err != nil {
		return nil, fmt.Errorf("解析刷新令牌创建时间：%w", err)
	}
	if rt.RevokedAt, err = timePtr(revoke); err != nil {
		return nil, fmt.Errorf("解析刷新令牌撤销时间：%w", err)
	}
	return &rt, nil
}

// ActiveRefreshTokenTx 读取未撤销、未过期的刷新令牌。
func ActiveRefreshTokenTx(ctx context.Context, tx *sql.Tx, tokenHash, userID string, now time.Time) (*RefreshToken, error) {
	rt, err := scanRefreshToken(tx.QueryRowContext(ctx, `SELECT id, user_id, device_id, token_hash,
		expires_at, revoked_at, created_at FROM refresh_tokens
		WHERE token_hash = ? AND user_id = ? AND revoked_at IS NULL AND expires_at > ?`,
		tokenHash, userID, textTime(now)))
	return rt, err
}

// RevokeRefreshTokenByHashTx 撤销当前用户的指定刷新令牌；返回是否真正撤销了一行。
func RevokeRefreshTokenByHashTx(ctx context.Context, tx *sql.Tx, userID, tokenHash string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE refresh_tokens SET revoked_at = ?
		WHERE user_id = ? AND token_hash = ? AND revoked_at IS NULL`, textTime(now), userID, tokenHash)
	if err != nil {
		return false, fmt.Errorf("撤销刷新令牌：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeviceByIDTx 读取用户自己的设备（含撤销状态），供刷新令牌续期时确认会话。
func DeviceByIDTx(ctx context.Context, tx *sql.Tx, userID, deviceID string) (*Device, error) {
	d, err := scanDevice(tx.QueryRowContext(ctx, `SELECT id, user_id, name, platform, app_version,
		os_version, device_model, last_ip, last_seen_at, revoked_at, created_at
		FROM devices WHERE id = ? AND user_id = ?`, deviceID, userID))
	return d, err
}

// TouchDeviceTx 刷新已有设备最近活跃时间；id 不存在时返回 false，由调用方决定补建设备。
func TouchDeviceTx(ctx context.Context, tx *sql.Tx, userID, deviceID string, now time.Time, ip *string) (bool, error) {
	query := `UPDATE devices SET last_seen_at = ?`
	args := []any{textTime(now)}
	if ip != nil {
		query += `, last_ip = ?`
		args = append(args, *ip)
	}
	query += ` WHERE id = ? AND user_id = ?`
	args = append(args, deviceID, userID)
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("更新设备活跃时间：%w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
