// Package admin 承载 Admin 运维（非 backup 管理域）业务逻辑。
//
// 语义对齐上游 src/routers/admin.py（fbcd7d5）：用户管理、概览、数据清理、
// 健康/设备/同步错误、日志、调试快照、RAG 状态与 5 条 backup 端点的存储/文件操作。
package admin

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/store"
)

// Notifier 是 WebSocket 广播接口；路由层用 WSHub 实现。
type Notifier interface {
	BroadcastToUser(userID string, payload map[string]any) error
}

// Options 是可注入的时钟、日志 ring、广播器与 RAG 服务。
type Options struct {
	Now           func() time.Time
	Ring          *loggingring.Ring
	Hub           Notifier
	RAG           RAGService
	Logger        *slog.Logger
	CleanupLogger *slog.Logger
	// OnLedgerRestored 在 restore 事务提交成功后调用，让 /sync/full 的进程内
	// 快照缓存失效。失败回滚不调用。
	OnLedgerRestored func(ledgerID string)
}

// Service 是 admin 域的依赖集合。
type Service struct {
	st            *store.Store
	cfg           *config.Config
	now           func() time.Time
	ring          *loggingring.Ring
	hub           Notifier
	rag           RAGService
	logger        *slog.Logger
	cleanupLogger *slog.Logger
	onRestored    []func(ledgerID string)
}

// New 构造 admin 服务。
func New(st *store.Store, cfg *config.Config, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("admin 服务缺少存储")
	}
	if cfg == nil {
		return nil, errors.New("admin 服务缺少配置")
	}
	logger := opts.Logger
	if logger == nil {
		logger = loggingring.Named(slog.Default(), loggingring.NameAdmin)
	}
	cleanupLogger := opts.CleanupLogger
	if cleanupLogger == nil {
		cleanupLogger = loggingring.Named(logger, loggingring.NameDataCleanup)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	rag := opts.RAG
	if rag == nil {
		defaultRAG, err := ragdocs.FromConfig(cfg, now, loggingring.Named(logger, loggingring.NameDocsRefresh))
		if err != nil {
			return nil, err
		}
		rag = defaultRAG
	}
	return &Service{
		st:            st,
		cfg:           cfg,
		now:           now,
		ring:          opts.Ring,
		hub:           opts.Hub,
		rag:           rag,
		logger:        logger,
		cleanupLogger: cleanupLogger,
		onRestored:    restoredHooks(opts.OnLedgerRestored),
	}, nil
}

func restoredHooks(fn func(string)) []func(string) {
	if fn == nil {
		return nil
	}
	return []func(string){fn}
}

// AddLedgerRestoredHook 追加 restore 提交后的回调（可多个；用于 /sync/full 缓存失效）。
func (s *Service) AddLedgerRestoredHook(fn func(ledgerID string)) {
	if s == nil || fn == nil {
		return
	}
	s.onRestored = append(s.onRestored, fn)
}

// Now 返回服务时钟当前时间。
func (s *Service) Now() time.Time { return s.now() }

func formatTime(t time.Time) string { return httpx.FormatTime(t) }

func formatTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return httpx.FormatTime(*t)
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func httpError(status int, message string) *httpx.APIError {
	return httpx.NewError(status, message)
}

func bodyValidationError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"body", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func (s *Service) internalErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	if s.logger != nil {
		s.logger.Error("admin 内部错误", "op", op, "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

func expandHome(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

// stringPtr 返回字符串指针，空串原样保留（调用方自行决定是否置 nil）。
//
//go:fix inline
func stringPtr(v string) *string { return new(v) }

func nullableString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func normalizeEmail(raw string) (string, *httpx.APIError) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	at := strings.LastIndex(normalized, "@")
	if at < 0 || !strings.Contains(normalized[at+1:], ".") {
		return "", bodyValidationError("email", "Invalid email format")
	}
	return normalized, nil
}

func (s *Service) onlineWindow() time.Duration {
	minutes := s.cfg.DeviceOnlineWindowMinutes
	if minutes <= 0 {
		minutes = 10
	}
	return time.Duration(minutes) * time.Minute
}

func (s *Service) apiPrefix() string { return s.cfg.APIPrefixOrDefault() }

func (s *Service) backupMaxUpload() int64 {
	if s.cfg.BackupMaxUploadBytes <= 0 {
		return 64 << 20
	}
	return s.cfg.BackupMaxUploadBytes
}

// userAdminOut 是 /admin/users 系列端点的响应形状。
type UserAdminOut struct {
	ID            string  `json:"id"`
	Email         string  `json:"email"`
	IsAdmin       bool    `json:"is_admin"`
	IsEnabled     bool    `json:"is_enabled"`
	CreatedAt     string  `json:"created_at"`
	DisplayName   *string `json:"display_name"`
	AvatarURL     *string `json:"avatar_url"`
	AvatarVersion int     `json:"avatar_version"`
}

// UserAdminListOut 是 GET /admin/users 响应。
type UserAdminListOut struct {
	Total int            `json:"total"`
	Items []UserAdminOut `json:"items"`
}

type profileRow struct {
	DisplayName   *string
	AvatarFileID  string
	AvatarVersion int
}

func scanProfileRow(row interface{ Scan(dest ...any) error }) (*profileRow, error) {
	var (
		displayName  *string
		avatarFileID *string
		version      int
	)
	if err := row.Scan(&displayName, &avatarFileID, &version); err != nil {
		return nil, err
	}
	p := &profileRow{DisplayName: displayName, AvatarVersion: version}
	if avatarFileID != nil {
		p.AvatarFileID = strings.TrimSpace(*avatarFileID)
	}
	return p, nil
}

func (s *Service) userOutFromRow(id, email string, isAdmin, isEnabled bool, createdAt time.Time, profile *profileRow) UserAdminOut {
	out := UserAdminOut{
		ID:        id,
		Email:     email,
		IsAdmin:   isAdmin,
		IsEnabled: isEnabled,
		CreatedAt: formatTime(createdAt),
	}
	if profile != nil {
		out.DisplayName = profile.DisplayName
		out.AvatarVersion = profile.AvatarVersion
		if profile.AvatarFileID != "" {
			url := s.apiPrefix() + "/profile/avatar/" + id + "?v=" + itoa(profile.AvatarVersion)
			out.AvatarURL = &url
		}
	}
	return out
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func (s *Service) profileFor(ctx context.Context, userID string) (*profileRow, error) {
	row := s.st.DB().QueryRowContext(ctx, `SELECT display_name, avatar_file_id, avatar_version
		FROM user_profiles WHERE user_id = ?`, userID)
	profile, err := scanProfileRow(row)
	if err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, err
	}
	return profile, nil
}

func (s *Service) userOutByID(ctx context.Context, userID string) (UserAdminOut, error) {
	var (
		email, createdAtRaw string
		admin, enabled      int
	)
	err := s.st.DB().QueryRowContext(ctx, `SELECT email, is_admin, is_enabled, created_at
		FROM users WHERE id = ?`, userID).Scan(&email, &admin, &enabled, &createdAtRaw)
	if err != nil {
		return UserAdminOut{}, err
	}
	createdAt, err := store.ParseTime(createdAtRaw)
	if err != nil {
		return UserAdminOut{}, err
	}
	profile, err := s.profileFor(ctx, userID)
	if err != nil {
		return UserAdminOut{}, err
	}
	return s.userOutFromRow(userID, email, admin != 0, enabled != 0, createdAt, profile), nil
}
