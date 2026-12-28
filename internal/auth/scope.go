package auth

import "slices"

// 客户端类型只区分 web 与 app：上游的 scope 授予与刷新回落都按这两个字面量判断。
const (
	ClientTypeApp = "app"
	ClientTypeWeb = "web"
)

// Scope 字面量与上游 security.py、契约端点表一一对应；不包含通配符或隐式管理员 scope。
const (
	ScopeAppWrite = "app_write"
	ScopeWebRead  = "web_read"
	ScopeWebWrite = "web_write"
	ScopeOpsWrite = "ops_write"
	ScopeMCPRead  = "mcp:read"
	ScopeMCPWrite = "mcp:write"
)

// NormalizeScopes 对应上游 `_normalize_scopes`：丢弃空串与重复项并保持首次出现的顺序。
// 返回值始终非 nil，使空集合在 JSON 里序列化为 `[]` 而不是 `null`。
func NormalizeScopes(scopes []string) []string {
	ordered := make([]string, 0, len(scopes))
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if scope == "" {
			continue
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		ordered = append(ordered, scope)
	}
	return ordered
}

// ResolveScopes 是登录/注册时默认 scope 授予规则：只有 client_type 精确等于 "web"
// 才得到 [web_read, web_write, ops_write]，其余（包括大小写变体与未知值）一律 [app_write]。
// 每次返回新切片，调用方改写它不会污染后续签发。
func ResolveScopes(clientType string) []string {
	if clientType == ClientTypeWeb {
		return []string{ScopeWebRead, ScopeWebWrite, ScopeOpsWrite}
	}
	return []string{ScopeAppWrite}
}

// ScopeSet 是令牌 scope 的集合视图；空串永不入集合，与上游 `if scope` 过滤一致。
type ScopeSet map[string]struct{}

// NewScopeSet 从令牌或数据库里的 scope 列表构造集合。
func NewScopeSet(scopes []string) ScopeSet {
	set := make(ScopeSet, len(scopes))
	for _, scope := range scopes {
		if scope != "" {
			set[scope] = struct{}{}
		}
	}
	return set
}

// Has 报告集合是否包含指定 scope；空串恒不匹配。
func (s ScopeSet) Has(scope string) bool {
	if scope == "" {
		return false
	}
	_, ok := s[scope]
	return ok
}

// AllowsAll 对应上游 require_scopes 的子集判断。required 为空时恒真，与上游空集合判定一致；
// 调用点必须传入契约里的非空 scope 常量。
func (s ScopeSet) AllowsAll(required ...string) bool {
	for _, scope := range required {
		if !s.Has(scope) {
			return false
		}
	}
	return true
}

// AllowsAny 对应上游 require_any_scopes 的 isdisjoint 判断；required 为空时恒真，与上游一致。
// 端点表里 `any(web_write,app_write)` 这类规则直接传入全部候选，不做隐式补全或收窄。
func (s ScopeSet) AllowsAny(required ...string) bool {
	if len(required) == 0 {
		return true
	}
	return slices.ContainsFunc(required, s.Has)
}

// ScopeSet 把已验签令牌里的 scopes 转成集合视图。
func (c SessionClaims) ScopeSet() ScopeSet {
	return NewScopeSet(c.Scopes)
}

// HasScope 报告令牌是否直接持有指定 scope。
func (c SessionClaims) HasScope(scope string) bool {
	return c.ScopeSet().Has(scope)
}

// AllowsAll 报告令牌是否同时持有全部 required scope。
func (c SessionClaims) AllowsAll(required ...string) bool {
	return c.ScopeSet().AllowsAll(required...)
}

// AllowsAny 报告令牌是否持有任一 required scope。
func (c SessionClaims) AllowsAny(required ...string) bool {
	return c.ScopeSet().AllowsAny(required...)
}
