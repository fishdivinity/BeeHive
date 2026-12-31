package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	challengeTTL        = 300 * time.Second
	deviceBumpThreshold = 60 * time.Second
	verifyRateLimit     = 5
	verifyRateWindow    = 60 * time.Second
	// verifyMaxBucketsPerIP 限制同一 IP 在 2FA 限流器里新建的桶数，
	// 防止随机合法形态 challenge 洪泛把全局 verify 桶填满。
	verifyMaxBucketsPerIP = 64
)

// AuthOptions 允许 main 或测试注入时钟、共享限流器、日志与版本策略。
type AuthOptions struct {
	Now func() time.Time
	// Limiter 与 AuthLimiter 同义；两者都设置时 AuthLimiter 优先。
	Limiter       *RateLimiter
	AuthLimiter   *RateLimiter
	VerifyLimiter *RateLimiter
	Logger        *slog.Logger
	VersionPolicy VersionPolicy
}

// Auth 封装认证所需的 TokenManager、限流器、时钟与存储访问。
// 它不持有包级可变业务状态，由 main 构造一次并注入路由器。
type Auth struct {
	cfg    *config.Config
	st     *store.Store
	tokens *auth.TokenManager
	now    func() time.Time
	policy VersionPolicy

	authLimiter   *RateLimiter
	verifyLimiter *RateLimiter
	logger        *slog.Logger

	// markRecoveryCodeUsed 默认为 store.MarkRecoveryCodeUsedTx；测试可注入以覆盖 CAS 失败路径。
	markRecoveryCodeUsed func(ctx context.Context, tx *sql.Tx, id int64, now time.Time) (bool, error)

	bumpMu    sync.Mutex
	bumpCache map[string]time.Time
}

// NewAuth 校验依赖并构造认证服务。
func NewAuth(cfg *config.Config, st *store.Store, opts AuthOptions) (*Auth, error) {
	if cfg == nil {
		return nil, errors.New("认证服务缺少配置")
	}
	if st == nil {
		return nil, errors.New("认证服务缺少存储")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	tokens, err := auth.NewTokenManager(cfg.JWTSecret, auth.WithClock(now))
	if err != nil {
		return nil, fmt.Errorf("构造 TokenManager：%w", err)
	}
	authLimiter := opts.AuthLimiter
	if authLimiter == nil {
		authLimiter = opts.Limiter
	}
	if authLimiter == nil {
		authLimiter = NewRateLimiter(now)
	}
	verifyLimiter := opts.VerifyLimiter
	if verifyLimiter == nil {
		verifyLimiter = NewRateLimiter(now)
	}
	return &Auth{
		cfg:           cfg,
		st:            st,
		tokens:        tokens,
		now:           now,
		policy:        opts.VersionPolicy.normalized(),
		authLimiter:   authLimiter,
		verifyLimiter: verifyLimiter,
		logger:        loggingring.Named(opts.Logger, loggingring.NameAuth),
		markRecoveryCodeUsed: func(ctx context.Context, tx *sql.Tx, id int64, now time.Time) (bool, error) {
			return store.MarkRecoveryCodeUsedTx(ctx, tx, id, now)
		},
		bumpCache: map[string]time.Time{},
	}, nil
}

func (a *Auth) accessExpireMinutes() int64 {
	if a.cfg.AccessTokenExpireMinutes <= 0 {
		return 60
	}
	return a.cfg.AccessTokenExpireMinutes
}

func (a *Auth) refreshExpireDays() int64 {
	if a.cfg.RefreshTokenExpireDays <= 0 {
		return 30
	}
	return a.cfg.RefreshTokenExpireDays
}

func (a *Auth) rateWindow() time.Duration {
	seconds := a.cfg.RateLimitWindowSeconds
	if seconds <= 0 {
		seconds = 60
	}
	return time.Duration(seconds) * time.Second
}

func (a *Auth) rateMax() int {
	if a.cfg.RateLimitMaxRequests <= 0 {
		return 30
	}
	return int(a.cfg.RateLimitMaxRequests)
}

func (a *Auth) skipAuthRateLimit() bool {
	return a.cfg.AppEnv == "test" || os.Getenv("PYTEST_CURRENT_TEST") != ""
}

func clientIP(c fiber.Ctx) string {
	ip := strings.TrimSpace(c.IP())
	if ip == "" {
		return "unknown"
	}
	return ip
}

func lastIPPtr(c fiber.Ctx) *string {
	ip := strings.TrimSpace(c.IP())
	if ip == "" {
		return nil
	}
	return &ip
}

func validationError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"body", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func decodeJSONBody(c fiber.Ctx, dst any, allowEmpty bool) *httpx.APIError {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		if allowEmpty {
			return nil
		}
		return validationError("body", "Field required")
	}
	if bytes.Equal(raw, []byte("null")) || raw[0] != '{' {
		return validationError("body", "Input should be a valid JSON object")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return validationError("body", "Invalid JSON body")
	}
	return nil
}

func normalizeEmail(raw string) (string, *httpx.APIError) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	at := strings.LastIndex(normalized, "@")
	if at < 0 || !strings.Contains(normalized[at+1:], ".") {
		return "", validationError("email", "Invalid email format")
	}
	return normalized, nil
}

func resolveClientType(raw *string) (string, *httpx.APIError) {
	if raw == nil {
		return auth.ClientTypeApp, nil
	}
	if *raw == auth.ClientTypeApp || *raw == auth.ClientTypeWeb {
		return *raw, nil
	}
	return "", validationError("client_type", "Input should be 'app' or 'web'")
}

type authDeviceFields struct {
	DeviceID    *string `json:"device_id"`
	DeviceName  *string `json:"device_name"`
	Platform    *string `json:"platform"`
	AppVersion  *string `json:"app_version"`
	OSVersion   *string `json:"os_version"`
	DeviceModel *string `json:"device_model"`
}

// optionalJSONString 区分 JSON 字段缺省、显式 null 与字符串值，避免把 null 当成缺省。
type optionalJSONString struct {
	Set   bool
	Null  bool
	Value string
}

// UnmarshalJSON 解析 JSON 字符串或 null，并记录 Set/Null 状态以区分字段缺省与显式 null。
func (o *optionalJSONString) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Null = true
		return nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return err
	}
	o.Value = value
	return nil
}

func (f authDeviceFields) upsertInput(c fiber.Ctx) store.UpsertDeviceInput {
	return store.UpsertDeviceInput{
		ID:          f.DeviceID,
		Name:        f.DeviceName,
		Platform:    f.Platform,
		AppVersion:  f.AppVersion,
		OSVersion:   f.OSVersion,
		DeviceModel: f.DeviceModel,
		LastIP:      lastIPPtr(c),
	}
}

func userOut(u *store.User) map[string]any {
	return map[string]any{
		"id":       u.ID,
		"email":    u.Email,
		"is_admin": u.IsAdmin,
	}
}

func formatTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return httpx.FormatTime(*t)
}

type issuedTokens struct {
	user         *store.User
	accessToken  string
	refreshToken string
	expiresIn    int64
	deviceID     string
	scopes       []string
}

func (a *Auth) issueTokensTx(ctx context.Context, tx *sql.Tx, user *store.User, device *store.Device, clientType string, scopes []string, now time.Time) (*issuedTokens, error) {
	targetScopes := auth.NormalizeScopes(scopes)
	accessTTL := time.Duration(a.accessExpireMinutes()) * time.Minute
	refreshTTL := time.Duration(a.refreshExpireDays()) * 24 * time.Hour

	accessToken, err := a.tokens.CreateAccessToken(user.ID, targetScopes, clientType, accessTTL)
	if err != nil {
		return nil, fmt.Errorf("签发 access token：%w", err)
	}
	refreshToken, err := a.tokens.CreateRefreshToken(user.ID, targetScopes, clientType, refreshTTL)
	if err != nil {
		return nil, fmt.Errorf("签发 refresh token：%w", err)
	}
	deviceID := device.ID
	if err := store.InsertRefreshTokenTx(ctx, tx, &store.RefreshToken{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		DeviceID:  &deviceID,
		TokenHash: auth.HashToken(refreshToken),
		ExpiresAt: now.Add(refreshTTL),
		CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	return &issuedTokens{
		user:         user,
		accessToken:  accessToken,
		refreshToken: refreshToken,
		expiresIn:    a.accessExpireMinutes() * 60,
		deviceID:     device.ID,
		scopes:       targetScopes,
	}, nil
}

func authTokenBody(t *issuedTokens) map[string]any {
	return map[string]any{
		"user":          userOut(t.user),
		"access_token":  t.accessToken,
		"refresh_token": t.refreshToken,
		"expires_in":    t.expiresIn,
		"device_id":     t.deviceID,
		"scopes":        t.scopes,
	}
}

func loginSuccessBody(t *issuedTokens) map[string]any {
	return map[string]any{
		"requires_2fa":      false,
		"user":              userOut(t.user),
		"access_token":      t.accessToken,
		"refresh_token":     t.refreshToken,
		"expires_in":        t.expiresIn,
		"device_id":         t.deviceID,
		"scopes":            t.scopes,
		"challenge_token":   nil,
		"available_methods": []string{},
	}
}

func loginChallengeBody(challenge string) map[string]any {
	return map[string]any{
		"requires_2fa":      true,
		"user":              nil,
		"access_token":      nil,
		"refresh_token":     nil,
		"expires_in":        nil,
		"device_id":         nil,
		"scopes":            []string{},
		"challenge_token":   challenge,
		"available_methods": []string{"totp", "recovery_code"},
	}
}

// mapStoreError 把账号唯一约束竞态映射成与上游相同的 409。
func mapUserInsertError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "unique constraint failed: users.email") {
		return httpx.NewError(http.StatusConflict, "Email already exists")
	}
	return err
}

// appErrOrInternal 把业务 APIError 原样返回，其它内部错误折叠成 500 且不泄露内部文本。
func (a *Auth) appErrOrInternal(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	if a.logger != nil {
		a.logger.Error("认证内部错误", "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }
