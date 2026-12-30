package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	// ScopeMCPRead 是 PAT scopes_json 里的读取权限值。
	ScopeMCPRead = "mcp:read"
	// ScopeMCPWrite 是 PAT scopes_json 里的写入权限值。
	ScopeMCPWrite = "mcp:write"
)

// AuthContext 是 PAT 鉴权通过后注入请求上下文与 tool 执行上下文的主体。
type AuthContext struct {
	UserID    string
	Scopes    map[string]struct{}
	PATID     string
	PATPrefix string
	PATName   string
	ClientIP  string
}

// HasScope 报告 PAT 是否带指定权限。
func (a *AuthContext) HasScope(scope string) bool {
	if a == nil {
		return false
	}
	_, ok := a.Scopes[scope]
	return ok
}

// SortedScopes 返回排序后的权限列表（get_bookkeeping_context.pat_scopes 等用）。
func (a *AuthContext) SortedScopes() []string {
	if a == nil {
		return []string{}
	}
	out := make([]string, 0, len(a.Scopes))
	for scope := range a.Scopes {
		out = append(out, scope)
	}
	sort.Strings(out)
	return out
}

// PATAuthenticator 校验 Bearer token 并返回主体；失败返回 *AuthError。
// 测试可注入 fake 替换数据库路径。
type PATAuthenticator interface {
	Authenticate(ctx context.Context, token, clientIP string) (*AuthContext, error)
}

// StoreAuthenticator 是默认的 PAT 校验：sha256 查表 → 常数时间比较 → 撤销/过期/用户启用状态。
// last_used 的刷新由中间件的 touch 钩子统一负责（每次请求都写，与上游 MCP 中间件一致）。
type StoreAuthenticator struct {
	Store *store.Store
	Now   func() time.Time
}

// Authenticate 实现 PATAuthenticator。
func (a *StoreAuthenticator) Authenticate(ctx context.Context, token, clientIP string) (*AuthContext, error) {
	if a == nil || a.Store == nil {
		return nil, &AuthError{Status: http.StatusInternalServerError, Message: "MCP authenticator is not configured"}
	}
	if !auth.LooksLikePAT(token) {
		return nil, &AuthError{Status: http.StatusForbidden, Message: "MCP endpoint requires a PAT"}
	}
	pat, err := a.Store.PATByHash(ctx, auth.HashToken(token))
	if err != nil {
		return nil, &AuthError{Status: http.StatusInternalServerError, Message: "Internal server error"}
	}
	if pat == nil || !auth.VerifyPAT(token, pat.TokenHash) {
		return nil, &AuthError{Status: http.StatusUnauthorized, Message: "Invalid token"}
	}
	if pat.RevokedAt != nil {
		return nil, &AuthError{Status: http.StatusUnauthorized, Message: "Token revoked"}
	}
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	if pat.ExpiresAt != nil && pat.ExpiresAt.Before(now) {
		return nil, &AuthError{Status: http.StatusUnauthorized, Message: "Token expired"}
	}
	user, err := a.Store.UserByID(ctx, pat.UserID)
	if err != nil {
		return nil, &AuthError{Status: http.StatusInternalServerError, Message: "Internal server error"}
	}
	if user == nil || !user.IsEnabled {
		return nil, &AuthError{Status: http.StatusForbidden, Message: "User disabled"}
	}
	return &AuthContext{
		UserID:    pat.UserID,
		Scopes:    parsePATScopes(pat.ScopesJSON),
		PATID:     pat.ID,
		PATPrefix: pat.Prefix,
		PATName:   pat.Name,
		ClientIP:  clientIP,
	}, nil
}

// parsePATScopes 解析 scopes_json；损坏、null 或非数组按空集（上游 try/except 语义）。
func parsePATScopes(raw string) map[string]struct{} {
	out := map[string]struct{}{}
	var values []any
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return out
	}
	for _, value := range values {
		if scope, ok := value.(string); ok {
			out[scope] = struct{}{}
		}
	}
	return out
}

type authContextKey struct{}

func contextWithAuth(ctx context.Context, auth *AuthContext) context.Context {
	return context.WithValue(ctx, authContextKey{}, auth)
}

func authFromContext(ctx context.Context) *AuthContext {
	auth, _ := ctx.Value(authContextKey{}).(*AuthContext)
	return auth
}

// ClientIPFromRequest 取对端 IP（不信任 X-Forwarded-For，与 Starlette request.client.host 对齐）。
func ClientIPFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// extractBearer 对齐上游：仅 "Bearer "（大小写不敏感）前缀，token 去首尾空白，空串视为缺失。
func extractBearer(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if len(header) < 7 || !strings.EqualFold(header[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

// PATTouchFunc 在鉴权成功后刷新 PAT 最近使用信息；失败不阻塞 tool 调用。
type PATTouchFunc func(ctx context.Context, auth *AuthContext) error

// PATAuth 是 6 条 MCP 路由共用的 PAT 守卫。
//
// 失败一律走 MCP 专属信封 {error:{code,message}}，且在协议处理之前返回；
// 成功把 AuthContext 注入 r.Context()，SDK 的 streamable 传输会保留 context value。
func PATAuth(next http.Handler, authenticator PATAuthenticator, touch PATTouchFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := extractBearer(r)
		if token == "" {
			writeErrorEnvelope(w, http.StatusUnauthorized, "Missing Authorization header")
			return
		}
		if !auth.LooksLikePAT(token) {
			writeErrorEnvelope(w, http.StatusForbidden, "MCP endpoint requires a PAT")
			return
		}
		if authenticator == nil {
			writeErrorEnvelope(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		authCtx, err := authenticator.Authenticate(r.Context(), token, ClientIPFromRequest(r))
		if err != nil {
			if authErr, ok := errors.AsType[*AuthError](err); ok {
				writeErrorEnvelope(w, authErr.Status, authErr.Message)
				return
			}
			writeErrorEnvelope(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if authCtx == nil {
			writeErrorEnvelope(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if authCtx.ClientIP == "" {
			authCtx.ClientIP = ClientIPFromRequest(r)
		}
		if touch != nil {
			_ = touch(r.Context(), authCtx)
		}
		next.ServeHTTP(w, r.WithContext(contextWithAuth(r.Context(), authCtx)))
	})
}
