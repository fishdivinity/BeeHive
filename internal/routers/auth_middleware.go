package routers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

type authContextKey struct{}

// skipVersionGateKey 由同步端点守卫设置：同步端点的版本门禁在 handler 内按
// body/query 设备与事务语义执行，不能在这里按 X-Device-ID/请求头提前拒绝。
type skipVersionGateKey struct{}

// AuthContext 是一次已通过 JWT access 校验的请求上下文。
// 只包含身份与授权结果，不携带令牌明文、密码或任何密钥。
type AuthContext struct {
	User       *store.User
	Scopes     []string
	ScopeSet   auth.ScopeSet
	Kind       auth.TokenKind
	ClientType string
	JWTID      string
}

// CurrentAuth 取出认证中间件写入的上下文；未认证时 ok=false。
func CurrentAuth(c fiber.Ctx) (AuthContext, bool) {
	ctx, ok := c.Locals(authContextKey{}).(AuthContext)
	return ctx, ok
}

// CurrentUser 取出当前已认证用户；供其他路由复用。
func CurrentUser(c fiber.Ctx) (*store.User, bool) {
	ctx, ok := CurrentAuth(c)
	if !ok || ctx.User == nil {
		return nil, false
	}
	return ctx.User, true
}

func unauthenticatedError() *httpx.APIError {
	return httpx.NewError(http.StatusUnauthorized, "Not authenticated")
}

func invalidTokenError() *httpx.APIError {
	return httpx.NewError(http.StatusUnauthorized, "Invalid token")
}

func forbidPATError() *httpx.APIError {
	return httpx.NewError(http.StatusForbidden, "PAT can only be used for MCP endpoints")
}

// Authenticate 解析 Bearer JWT access、加载用户、写入请求上下文，并执行设备活跃与版本门禁。
// 不调用 c.Next()，便于作为路由内部控制或其他端点的复用入口。
func (a *Auth) Authenticate(c fiber.Ctx) error {
	token, err := auth.ParseBearer(c.Get(fiber.HeaderAuthorization))
	if err != nil {
		if errors.Is(err, auth.ErrMissingBearer) {
			return unauthenticatedError()
		}
		return invalidTokenError()
	}
	if auth.ClassifyToken(token) == auth.TokenKindPAT {
		return forbidPATError()
	}
	claims, err := a.tokens.ParseAccessToken(token)
	if err != nil {
		return invalidTokenError()
	}
	ctx := c.Context()
	user, err := a.st.UserByID(ctx, claims.Subject)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if user == nil {
		return httpx.NewError(http.StatusUnauthorized, "User not found")
	}
	if !user.IsEnabled {
		return httpx.NewError(http.StatusForbidden, "User disabled")
	}

	authCtx := AuthContext{
		User:       user,
		Scopes:     append([]string(nil), claims.Scopes...),
		ScopeSet:   claims.ScopeSet(),
		Kind:       auth.TokenKindJWT,
		ClientType: claims.ClientType,
		JWTID:      claims.JTI,
	}
	c.Locals(authContextKey{}, authCtx)

	deviceID := strings.TrimSpace(c.Get(httpx.HeaderDeviceID))
	var device *store.Device
	if deviceID != "" {
		device, err = a.st.DeviceByID(ctx, user.ID, deviceID)
		if err != nil {
			if a.logger != nil {
				a.logger.Warn("读取请求设备失败", "user_id", user.ID, "error", err)
			}
			device = nil
		} else if device != nil {
			a.bumpDeviceLastSeen(user.ID, device.ID)
		}
	}
	if skip, _ := c.Locals(skipVersionGateKey{}).(bool); skip {
		return nil
	}
	return a.enforceVersion(c, user.ID, claims.ClientType, device)
}

// RequireAuth 是 Fiber 中间件形态的认证守卫。
func (a *Auth) RequireAuth(c fiber.Ctx) error {
	if err := a.Authenticate(c); err != nil {
		return err
	}
	return c.Next()
}

// RequireAnyScopes 是自包含中间件：认证 + 任一 scope 命中。
func (a *Auth) RequireAnyScopes(required ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := a.Authenticate(c); err != nil {
			return err
		}
		authCtx, _ := CurrentAuth(c)
		if !authCtx.ScopeSet.AllowsAny(required...) {
			return httpx.NewError(http.StatusForbidden, "Insufficient scope")
		}
		return c.Next()
	}
}

// RequireScopes 是自包含中间件：认证 + 全部 required scope 命中。
func (a *Auth) RequireScopes(required ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := a.Authenticate(c); err != nil {
			return err
		}
		authCtx, _ := CurrentAuth(c)
		if !authCtx.ScopeSet.AllowsAll(required...) {
			return httpx.NewError(http.StatusForbidden, "Insufficient scope")
		}
		return c.Next()
	}
}

func (a *Auth) protect(c fiber.Ctx, anyOf, allOf []string, next fiber.Handler) error {
	if err := a.Authenticate(c); err != nil {
		return err
	}
	authCtx, _ := CurrentAuth(c)
	if len(anyOf) > 0 && !authCtx.ScopeSet.AllowsAny(anyOf...) {
		return httpx.NewError(http.StatusForbidden, "Insufficient scope")
	}
	if len(allOf) > 0 && !authCtx.ScopeSet.AllowsAll(allOf...) {
		return httpx.NewError(http.StatusForbidden, "Insufficient scope")
	}
	return next(c)
}

func (a *Auth) protected(anyOf, allOf []string, next fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		return a.protect(c, anyOf, allOf, next)
	}
}

// protectedScope 按契约里的完整 scope 谓词（含 admin 原子与 all(...)）守卫。
// admin/ops 端点不能放进 protected 的 any/all 参数：admin 不是 token scope，
// 而是 users.is_admin；PAT 仍由 Authenticate 统一拒绝。
func (a *Auth) protectedScope(expr contract.ScopeExpr, next fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := a.Authenticate(c); err != nil {
			return err
		}
		authCtx, ok := CurrentAuth(c)
		if !ok || authCtx.User == nil {
			return unauthenticatedError()
		}
		scopes := make(map[string]bool, len(authCtx.ScopeSet))
		for scope := range authCtx.ScopeSet {
			scopes[scope] = true
		}
		if expr.Allows(scopes, authCtx.User.IsAdmin) {
			return next(c)
		}
		// 上游依赖顺序：先 scope 后 admin。scope 已满足但缺 admin 时才报
		// "Admin required"；两者都缺仍是 "Insufficient scope"。
		needsAdmin := false
		nonAdminAtoms := make([]contract.ScopeAtom, 0, len(expr.Atoms))
		for _, atom := range expr.Atoms {
			if atom == contract.ScopeAdmin {
				needsAdmin = true
				continue
			}
			nonAdminAtoms = append(nonAdminAtoms, atom)
		}
		scopesSatisfied := false
		switch expr.Kind {
		case contract.ScopeAllOf:
			scopesSatisfied = true
			for _, atom := range nonAdminAtoms {
				if !scopes[string(atom)] {
					scopesSatisfied = false
					break
				}
			}
		case contract.ScopeAnyOf:
			for _, atom := range nonAdminAtoms {
				if scopes[string(atom)] {
					scopesSatisfied = true
					break
				}
			}
		case contract.ScopeIdentity:
			scopesSatisfied = true
		default:
			scopesSatisfied = true
		}
		if needsAdmin && scopesSatisfied && !authCtx.User.IsAdmin {
			return httpx.NewError(http.StatusForbidden, "Admin required")
		}
		return httpx.NewError(http.StatusForbidden, "Insufficient scope")
	}
}

func (a *Auth) enforceVersion(c fiber.Ctx, userID, clientType string, device *store.Device) error {
	if clientType == auth.ClientTypeWeb {
		return nil
	}
	if device != nil && strings.EqualFold(strings.TrimSpace(device.Platform), "web") {
		return nil
	}
	headerVersion := extractClientAppVersion(c.Get(HeaderAppVersion))
	if device != nil && headerVersion != "" {
		current := ""
		if device.AppVersion != nil {
			current = *device.AppVersion
		}
		if current != headerVersion {
			ok, err := a.st.SetDeviceAppVersion(c.Context(), userID, device.ID, headerVersion)
			if err != nil && a.logger != nil {
				a.logger.Warn("刷新设备版本失败", "user_id", userID, "device_id", device.ID, "error", err)
			} else if ok {
				v := headerVersion
				device.AppVersion = &v
			}
		}
	}
	effective := headerVersion
	if effective == "" && device != nil && device.AppVersion != nil {
		effective = *device.AppVersion
	}
	if isVersionBelow(effective, a.policy.MinAppVersion) {
		return appUpgradeRequiredError(a.policy, effective)
	}
	return nil
}

// CheckClientVersion 供同步端点在拿到 body/query 里的 device 后复用同一门禁。
// 它刷新设备版本并在低于下限时返回 426；web 设备不拦截。
func (a *Auth) CheckClientVersion(c fiber.Ctx, clientType string, device *store.Device) error {
	userID := ""
	if authCtx, ok := CurrentAuth(c); ok && authCtx.User != nil {
		userID = authCtx.User.ID
	}
	if device != nil && userID != "" {
		return a.enforceVersion(c, userID, clientType, device)
	}
	return a.enforceVersion(c, userID, clientType, device)
}

// CheckClientVersionTx 是同步端点在事务里更新 device.app_version 的版本。
func (a *Auth) CheckClientVersionTx(ctx context.Context, tx *sql.Tx, c fiber.Ctx, userID, clientType string, device *store.Device) error {
	if clientType == auth.ClientTypeWeb || (device != nil && strings.EqualFold(strings.TrimSpace(device.Platform), "web")) {
		return nil
	}
	headerVersion := extractClientAppVersion(c.Get(HeaderAppVersion))
	if device != nil && headerVersion != "" {
		current := ""
		if device.AppVersion != nil {
			current = *device.AppVersion
		}
		if current != headerVersion {
			if _, err := store.SetDeviceAppVersionTx(ctx, tx, userID, device.ID, headerVersion); err != nil {
				return err
			}
			v := headerVersion
			device.AppVersion = &v
		}
	}
	effective := headerVersion
	if effective == "" && device != nil && device.AppVersion != nil {
		effective = *device.AppVersion
	}
	if isVersionBelow(effective, a.policy.MinAppVersion) {
		return appUpgradeRequiredError(a.policy, effective)
	}
	return nil
}

// bumpDeviceLastSeen 以 60 秒节流写 devices.last_seen_at；写失败不影响请求主流程。
func (a *Auth) bumpDeviceLastSeen(userID, deviceID string) {
	now := a.now()
	a.bumpMu.Lock()
	if last, ok := a.bumpCache[deviceID]; ok && now.Sub(last) < deviceBumpThreshold {
		a.bumpMu.Unlock()
		return
	}
	a.bumpCache[deviceID] = now
	a.bumpMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := a.st.TouchDevice(ctx, userID, deviceID, now, nil); err != nil && a.logger != nil {
		a.logger.Warn("刷新设备活跃时间失败", "user_id", userID, "device_id", deviceID, "error", err)
	}
}
