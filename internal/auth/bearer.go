package auth

import (
	"errors"
	"strings"
)

// Authorization 头解析错误。与上游 OAuth2PasswordBearer 对齐：缺失凭据与非法 scheme 要分开
// 供路由层决定是否回 401 的 WWW-Authenticate。
var (
	ErrMissingBearer = errors.New("auth: missing bearer token")
	ErrInvalidBearer = errors.New("auth: invalid Authorization header")
)

const bearerScheme = "bearer"

// ParseBearer 从 Authorization 头取出 Bearer 令牌，scheme 大小写不敏感（RFC 6750 与上游一致）。
// 只去掉头两端空白并拒绝令牌内部空白，避免把 "Bearer a b" 之类拼接串带进校验路径。
func ParseBearer(header string) (string, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", ErrMissingBearer
	}
	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, bearerScheme) {
		return "", ErrInvalidBearer
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", ErrInvalidBearer
	}
	return token, nil
}

// TokenKind 是 Authorization 令牌的两条校验路径；上游按前缀严格分流，互不相通。
type TokenKind string

// TokenKind 的两种取值。
const (
	TokenKindJWT TokenKind = "jwt"
	TokenKindPAT TokenKind = "pat"
)

// ClassifyToken 复刻上游 looks_like_pat 的二元分流：前缀是 bcmcp_ 的走 PAT（只允许 MCP），
// 其余一律先当 JWT 处理再由解析器拒绝；不会尝试把 PAT 当 JWT 解或反过来。
func ClassifyToken(token string) TokenKind {
	if LooksLikePAT(token) {
		return TokenKindPAT
	}
	return TokenKindJWT
}
