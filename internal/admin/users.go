package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

// ListUsers 对应 GET /admin/users：分页、q 模糊匹配 email/id、status 过滤，
// 排序 created_at DESC, id DESC。
func (s *Service) ListUsers(ctx context.Context, q, status string, limit, offset int) (*UserAdminListOut, error) {
	conditions := make([]string, 0, 3)
	args := make([]any, 0, 6)
	if strings.TrimSpace(q) != "" {
		like := "%" + strings.TrimSpace(q) + "%"
		conditions = append(conditions, "(LOWER(email) LIKE LOWER(?) OR LOWER(id) LIKE LOWER(?))")
		args = append(args, like, like)
	}
	switch status {
	case "enabled":
		conditions = append(conditions, "is_enabled = 1")
	case "disabled":
		conditions = append(conditions, "is_enabled = 0")
	case "all", "":
	default:
		return nil, bodyValidationError("status", "Input should be 'enabled', 'disabled' or 'all'")
	}
	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}
	db := s.st.ReadDB()
	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`+where, args...).Scan(&total); err != nil {
		return nil, s.internalErr("list users total", err)
	}
	query := `SELECT id, email, is_admin, is_enabled, created_at FROM users` + where +
		` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	rows, err := db.QueryContext(ctx, query, append(append([]any(nil), args...), limit, offset)...)
	if err != nil {
		return nil, s.internalErr("list users", err)
	}
	defer rows.Close()
	type row struct {
		id, email, createdRaw string
		admin, enabled        int
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.email, &r.admin, &r.enabled, &r.createdRaw); err != nil {
			return nil, s.internalErr("scan user", err)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("list users rows", err)
	}
	ids := make([]string, 0, len(list))
	for _, r := range list {
		ids = append(ids, r.id)
	}
	profiles, err := s.loadProfileMap(ctx, ids)
	if err != nil {
		return nil, s.internalErr("load profiles", err)
	}
	items := make([]UserAdminOut, 0, len(list))
	for _, r := range list {
		created, err := store.ParseTime(r.createdRaw)
		if err != nil {
			return nil, s.internalErr("parse user created_at", err)
		}
		items = append(items, s.userOutFromRow(r.id, r.email, r.admin != 0, r.enabled != 0, created, profiles[r.id]))
	}
	return &UserAdminListOut{Total: total, Items: items}, nil
}

func (s *Service) loadProfileMap(ctx context.Context, ids []string) (map[string]*profileRow, error) {
	out := map[string]*profileRow{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT user_id, display_name, avatar_file_id, avatar_version
		FROM user_profiles WHERE user_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var displayName, avatarFileID *string
		var version int
		if err := rows.Scan(&uid, &displayName, &avatarFileID, &version); err != nil {
			return nil, err
		}
		p := &profileRow{DisplayName: displayName, AvatarVersion: version}
		if avatarFileID != nil {
			p.AvatarFileID = strings.TrimSpace(*avatarFileID)
		}
		out[uid] = p
	}
	return out, rows.Err()
}

// PatchUserInput 是 PATCH /admin/users/{user_id} 的输入。
type PatchUserInput struct {
	Email     *string
	IsEnabled *bool
}

// PatchUser 修改邮箱/启用状态；无变化时跳过审计。
func (s *Service) PatchUser(ctx context.Context, actor *store.User, targetID string, in PatchUserInput) (UserAdminOut, error) {
	var normalizedEmail *string
	if in.Email != nil {
		normalized := strings.ToLower(strings.TrimSpace(*in.Email))
		if normalized != "" {
			validated, apiErr := normalizeEmail(normalized)
			if apiErr != nil {
				return UserAdminOut{}, apiErr
			}
			normalizedEmail = &validated
		}
	}
	now := s.now()
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		target, err := store.UserByIDTx(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if target == nil {
			return httpError(404, "User not found")
		}
		changes := map[string]any{}
		if normalizedEmail != nil && *normalizedEmail != target.Email {
			var clashID string
			err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email = ? AND id != ?`, *normalizedEmail, target.ID).Scan(&clashID)
			if err == nil {
				return httpError(409, "Email already in use")
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE users SET email = ? WHERE id = ?`, *normalizedEmail, target.ID); err != nil {
				return err
			}
			changes["email"] = *normalizedEmail
		}
		if in.IsEnabled != nil && *in.IsEnabled != target.IsEnabled {
			if !*in.IsEnabled && target.IsAdmin {
				return httpError(400, "Cannot disable an admin user")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE users SET is_enabled = ? WHERE id = ?`, boolToInt(*in.IsEnabled), target.ID); err != nil {
				return err
			}
			changes["isEnabled"] = *in.IsEnabled
		}
		if len(changes) == 0 {
			return nil
		}
		metadata := map[string]any{"targetUserId": target.ID}
		maps.Copy(metadata, changes)
		if err := store.InsertAuditLogTx(ctx, tx, &actor.ID, nil, "admin_user_patch", metadata, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return UserAdminOut{}, s.internalErr("patch user", err)
	}
	out, err := s.userOutByID(ctx, targetID)
	if err != nil {
		return UserAdminOut{}, s.internalErr("patch user out", err)
	}
	return out, nil
}

// ChangeUserPassword 校验操作者自己的密码后改目标用户密码，并撤销其全部未撤销 refresh token。
func (s *Service) ChangeUserPassword(ctx context.Context, actor *store.User, targetID, adminPassword, newPassword string) (UserAdminOut, error) {
	ok, err := security.VerifyPassword(adminPassword, actor.PasswordHash)
	if err != nil || !ok {
		return UserAdminOut{}, httpError(401, "Admin password mismatch")
	}
	hash, err := security.HashPassword(newPassword)
	if err != nil {
		return UserAdminOut{}, s.internalErr("hash password", err)
	}
	now := s.now()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		target, err := store.UserByIDTx(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if target == nil {
			return httpError(404, "User not found")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, target.ID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE refresh_tokens SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, store.FormatTime(now), target.ID)
		if err != nil {
			return err
		}
		revoked, _ := res.RowsAffected()
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, nil, "admin_user_password_change",
			map[string]any{"targetUserId": target.ID, "revokedRefreshTokens": revoked}, now)
	})
	if err != nil {
		return UserAdminOut{}, s.internalErr("change password", err)
	}
	out, err := s.userOutByID(ctx, targetID)
	if err != nil {
		return UserAdminOut{}, s.internalErr("change password out", err)
	}
	return out, nil
}

// DeleteUser 软删用户：置 is_enabled=0、is_admin=0，撤销 refresh token 与设备。
func (s *Service) DeleteUser(ctx context.Context, actor *store.User, targetID string) (UserAdminOut, error) {
	now := s.now()
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		target, err := store.UserByIDTx(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if target == nil {
			return httpError(404, "User not found")
		}
		if target.ID == actor.ID {
			return httpError(400, "Cannot delete current admin user")
		}
		if target.IsAdmin {
			return httpError(400, "Cannot delete an admin user")
		}
		if target.IsAdmin && target.IsEnabled {
			var remaining int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users
				WHERE id != ? AND is_admin = 1 AND is_enabled = 1`, target.ID).Scan(&remaining); err != nil {
				return err
			}
			if remaining == 0 {
				return httpError(400, "Cannot delete last enabled admin user")
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET is_enabled = 0, is_admin = 0 WHERE id = ?`, target.ID); err != nil {
			return err
		}
		tokenRes, err := tx.ExecContext(ctx, `UPDATE refresh_tokens SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, store.FormatTime(now), target.ID)
		if err != nil {
			return err
		}
		revokedTokens, _ := tokenRes.RowsAffected()
		deviceRes, err := tx.ExecContext(ctx, `UPDATE devices SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, store.FormatTime(now), target.ID)
		if err != nil {
			return err
		}
		revokedDevices, _ := deviceRes.RowsAffected()
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, nil, "admin_user_soft_delete",
			map[string]any{
				"targetUserId":         target.ID,
				"targetEmail":          target.Email,
				"revokedRefreshTokens": revokedTokens,
				"revokedDevices":       revokedDevices,
			}, now)
	})
	if err != nil {
		return UserAdminOut{}, s.internalErr("delete user", err)
	}
	out, err := s.userOutByID(ctx, targetID)
	if err != nil {
		return UserAdminOut{}, s.internalErr("delete user out", err)
	}
	return out, nil
}

// CreateUser 创建普通用户；is_admin 硬锁为 false，请求值只进审计。
func (s *Service) CreateUser(ctx context.Context, actor *store.User, email, password string, requestedIsAdmin, isEnabled bool) (UserAdminOut, error) {
	if len([]rune(password)) < 6 {
		return UserAdminOut{}, httpError(400, "User password too short")
	}
	normalized, apiErr := normalizeEmail(email)
	if apiErr != nil {
		return UserAdminOut{}, apiErr
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return UserAdminOut{}, s.internalErr("hash password", err)
	}
	now := s.now()
	newID := uuid.NewString()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		var existingID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email = ?`, normalized).Scan(&existingID)
		if err == nil {
			return httpError(409, "User email exists")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		user := &store.User{
			ID:           newID,
			Email:        normalized,
			PasswordHash: hash,
			IsAdmin:      false,
			IsEnabled:    isEnabled,
			CreatedAt:    now,
		}
		if err := store.InsertUserTx(ctx, tx, user); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique constraint failed: users.email") {
				return httpError(409, "User email exists")
			}
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, nil, "admin_user_create",
			map[string]any{
				"targetUserId":     user.ID,
				"targetEmail":      user.Email,
				"isAdmin":          user.IsAdmin,
				"isEnabled":        user.IsEnabled,
				"requestedIsAdmin": requestedIsAdmin,
			}, now)
	})
	if err != nil {
		return UserAdminOut{}, s.internalErr("create user", err)
	}
	out, err := s.userOutByID(ctx, newID)
	if err != nil {
		return UserAdminOut{}, s.internalErr("create user out", err)
	}
	if s.logger != nil {
		s.logger.Info("admin.user.create", "actor", actor.ID, "target", newID)
	}
	return out, nil
}

// OverviewOut 是 GET /admin/overview 响应。
type OverviewOut struct {
	UsersTotal        int64 `json:"users_total"`
	UsersEnabledTotal int64 `json:"users_enabled_total"`
	LedgersTotal      int64 `json:"ledgers_total"`
	TransactionsTotal int64 `json:"transactions_total"`
	AccountsTotal     int64 `json:"accounts_total"`
	CategoriesTotal   int64 `json:"categories_total"`
	TagsTotal         int64 `json:"tags_total"`
}

// Overview 按上游规则统计计数（projection 是权威源）。
func (s *Service) Overview(ctx context.Context) (*OverviewOut, error) {
	db := s.st.ReadDB()
	out := &OverviewOut{}
	counts := []struct {
		query string
		dest  *int64
	}{
		{`SELECT COUNT(*) FROM users`, &out.UsersTotal},
		{`SELECT COUNT(*) FROM users WHERE is_enabled = 1`, &out.UsersEnabledTotal},
		{`SELECT COUNT(*) FROM ledgers`, &out.LedgersTotal},
		{`SELECT COUNT(*) FROM read_tx_projection`, &out.TransactionsTotal},
		{`SELECT COUNT(*) FROM user_account_projection`, &out.AccountsTotal},
		{`SELECT COUNT(*) FROM user_category_projection`, &out.CategoriesTotal},
		{`SELECT COUNT(*) FROM user_tag_projection`, &out.TagsTotal},
	}
	for _, c := range counts {
		if err := db.QueryRowContext(ctx, c.query).Scan(c.dest); err != nil {
			return nil, s.internalErr("overview", err)
		}
	}
	return out, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Service) logAdminInfo(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

var _ = fmt.Sprintf
var _ = time.Now
var _ = httpx.FormatTime
