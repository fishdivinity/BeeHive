package contract

import (
	"fmt"
	"slices"
	"strings"
)

// ScopeAtom 是 scope 谓词里允许出现的最小单位。
type ScopeAtom string

// 身份原子只判断"调用方是谁"，不涉及 scope 集合。
const (
	ScopePublic        ScopeAtom = "public"
	ScopeAuthenticated ScopeAtom = "authenticated"
	ScopePAT           ScopeAtom = "pat"
)

// scope 原子是授权矩阵的名字，与登录时签发的 scope 一一对应。
const (
	ScopeAdmin    ScopeAtom = "admin"
	ScopeAppWrite ScopeAtom = "app_write"
	ScopeWebRead  ScopeAtom = "web_read"
	ScopeWebWrite ScopeAtom = "web_write"
	ScopeOpsWrite ScopeAtom = "ops_write"
	ScopeMCPRead  ScopeAtom = "mcp:read"
	ScopeMCPWrite ScopeAtom = "mcp:write"
)

var identityAtoms = map[ScopeAtom]bool{
	ScopePublic: true, ScopeAuthenticated: true, ScopePAT: true,
}

var grantAtoms = map[ScopeAtom]bool{
	ScopeAdmin: true, ScopeAppWrite: true, ScopeWebRead: true,
	ScopeWebWrite: true, ScopeOpsWrite: true, ScopeMCPRead: true, ScopeMCPWrite: true,
}

// ScopeKind 是谓词的形状：身份判定，或原子的任取 / 全取。
type ScopeKind string

// 谓词的三种形状。
const (
	ScopeIdentity ScopeKind = "identity"
	ScopeAnyOf    ScopeKind = "any"
	ScopeAllOf    ScopeKind = "all"
)

// ScopeExpr 是解析后的 scope 谓词。
//
// 身份谓词只有单个原子（public / authenticated / pat）；any / all 只含授权原子。
// 允许 any 里出现 admin：admin 端点就是"再判一次 is_admin"。
type ScopeExpr struct {
	Kind  ScopeKind
	Atoms []ScopeAtom
}

// ParseScope 解析文档里的 scope 写法。文法只允许三种形状，嵌套不支持：
//
//	public | authenticated | pat
//	any(原子, 原子, …)
//	all(原子, 原子, …)
func ParseScope(s string) (ScopeExpr, error) {
	raw := strings.TrimSpace(strings.Trim(s, "`"))
	if raw == "" {
		return ScopeExpr{}, fmt.Errorf("scope 为空")
	}
	for _, prefix := range []struct {
		text string
		kind ScopeKind
	}{{"any(", ScopeAnyOf}, {"all(", ScopeAllOf}} {
		if strings.HasPrefix(raw, prefix.text) {
			if !strings.HasSuffix(raw, ")") {
				return ScopeExpr{}, fmt.Errorf("scope %q 缺少右括号", raw)
			}
			body := raw[len(prefix.text) : len(raw)-1]
			atoms, err := parseScopeAtoms(body, prefix.kind)
			if err != nil {
				return ScopeExpr{}, err
			}
			return ScopeExpr{Kind: prefix.kind, Atoms: atoms}, nil
		}
	}
	atom := ScopeAtom(raw)
	switch {
	case identityAtoms[atom]:
		return ScopeExpr{Kind: ScopeIdentity, Atoms: []ScopeAtom{atom}}, nil
	case grantAtoms[atom]:
		// 裸授权原子等价于"必须持有该 scope"，与 require_scopes(单个) 同义。
		return ScopeExpr{Kind: ScopeAllOf, Atoms: []ScopeAtom{atom}}, nil
	default:
		return ScopeExpr{}, fmt.Errorf("scope %q 不是身份原子、授权原子，也不是 any(...) / all(...)", raw)
	}
}

func parseScopeAtoms(body string, kind ScopeKind) ([]ScopeAtom, error) {
	parts := strings.Split(body, ",")
	atoms := make([]ScopeAtom, 0, len(parts))
	for _, part := range parts {
		atom := ScopeAtom(strings.TrimSpace(part))
		if !grantAtoms[atom] {
			return nil, fmt.Errorf("%s(...) 里的 %q 不是授权原子", kind, atom)
		}
		atoms = append(atoms, atom)
	}
	if len(atoms) == 0 {
		return nil, fmt.Errorf("%s(...) 里没有原子", kind)
	}
	return atoms, nil
}

// String 输出规范化写法，用于与文档逐字比对。
func (e ScopeExpr) String() string {
	// 单原子时 any / all 没有区别，都写成裸原子。
	if len(e.Atoms) == 1 {
		return string(e.Atoms[0])
	}
	parts := make([]string, len(e.Atoms))
	for i, a := range e.Atoms {
		parts[i] = string(a)
	}
	return string(e.Kind) + "(" + strings.Join(parts, ",") + ")"
}

// Allows 判断一次已通过身份校验的请求是否满足谓词。
// scopes 是令牌里的 scope 集合；admin 是用户的 is_admin 结果。
func (e ScopeExpr) Allows(scopes map[string]bool, admin bool) bool {
	satisfied := func(a ScopeAtom) bool {
		if a == ScopeAdmin {
			return admin
		}
		return scopes[string(a)]
	}
	switch e.Kind {
	case ScopeIdentity:
		// 身份已在调用前校验：走到这里就说明 token / PAT 合法。
		return true
	case ScopeAnyOf:
		return slices.ContainsFunc(e.Atoms, satisfied)
	case ScopeAllOf:
		for _, a := range e.Atoms {
			if !satisfied(a) {
				return false
			}
		}
		return true
	}
	return false
}
