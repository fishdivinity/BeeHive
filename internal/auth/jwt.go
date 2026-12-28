package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// JWT 校验错误哨兵。错误文本不携带密钥或令牌本身，调用方按类型映射 401/403，
// 不要把底层错误直接回显给客户端。
var (
	ErrEmptySecret        = errors.New("auth: JWT secret must not be empty")
	ErrEmptySubject       = errors.New("auth: token subject must not be empty")
	ErrEmptyClientType    = errors.New("auth: token client_type must not be empty")
	ErrInvalidTTL         = errors.New("auth: token TTL must be at least one second")
	ErrTokenMalformed     = errors.New("auth: malformed token")
	ErrTokenAlg           = errors.New("auth: unsupported token algorithm")
	ErrTokenSignature     = errors.New("auth: invalid token signature")
	ErrTokenExpired       = errors.New("auth: token expired")
	ErrTokenType          = errors.New("auth: unexpected token type")
	ErrTokenInvalidClaims = errors.New("auth: invalid token claims")
)

// TokenType 对应上游 payload 的 type 字段，也是拒绝令牌混用的第一道边界。
type TokenType string

// 上游 security.py 签发的三种 JWT 类型。
const (
	TokenTypeAccess        TokenType = "access"
	TokenTypeRefresh       TokenType = "refresh"
	TokenTypeTOTPChallenge TokenType = "totp_challenge"
)

const (
	jwtAlgorithm = "HS256"
	// 与 PyJWT 的头部输出逐字节一致（键按 alg、typ 排列），便于与 Python 的实现比对。
	jwtHeaderHS256 = `{"alg":"HS256","typ":"JWT"}`
)

// TokenManager 持有 HS256 密钥；零值不可用，必须经 NewTokenManager 构造。
type TokenManager struct {
	secret []byte
	now    func() time.Time
	newJTI func() (string, error)
}

// Option 定制 TokenManager 的时间与 jti 来源。
type Option func(*TokenManager)

// WithClock 注入时钟；nil 会被忽略。生产不传，默认 time.Now。
func WithClock(now func() time.Time) Option {
	return func(m *TokenManager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithJTIGenerator 注入 jti 生成器；nil 会被忽略。生产不传，默认 uuid4 hex，
// 测试用它生成可复现的令牌向量。
func WithJTIGenerator(generate func() (string, error)) Option {
	return func(m *TokenManager) {
		if generate != nil {
			m.newJTI = generate
		}
	}
}

// NewTokenManager 用 JWT_SECRET 原样构造 HS256 管理器。密钥强度由 config 的启动校验负责，
// 这里只拒绝空密钥，防止意外以空 key 签发可被任意伪造的令牌（dev/test 仍允许短密钥）。
func NewTokenManager(secret string, opts ...Option) (*TokenManager, error) {
	if secret == "" {
		return nil, ErrEmptySecret
	}
	m := &TokenManager{
		secret: []byte(secret),
		now:    time.Now,
		newJTI: newUUID4Hex,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// SessionClaims 是 access / refresh 令牌解出的可信载荷。Scopes 保持令牌里的顺序，
// 判定时通过 ScopeSet 做集合运算。
type SessionClaims struct {
	Subject    string
	ClientType string
	Scopes     []string
	JTI        string
	IssuedAt   time.Time
	ExpiresAt  time.Time
}

// ChallengeClaims 是 2FA challenge 令牌的载荷。上游 challenge 不携带 scopes，
// 校验通过后只用来确认 sub 与有效期，真正的 scope 在兑换时重新授予。
type ChallengeClaims struct {
	Subject    string
	ClientType string
	JTI        string
	IssuedAt   time.Time
	ExpiresAt  time.Time
}

// 字段顺序与上游 payload 字典的插入顺序一致，令牌可与 PyJWT 输出逐字节对照。
type wireSessionClaims struct {
	Sub        string    `json:"sub"`
	Type       TokenType `json:"type"`
	ClientType string    `json:"client_type"`
	Scopes     []string  `json:"scopes"`
	JTI        string    `json:"jti"`
	IAT        int64     `json:"iat"`
	Exp        int64     `json:"exp"`
}

type wireChallengeClaims struct {
	Sub        string    `json:"sub"`
	Type       TokenType `json:"type"`
	ClientType string    `json:"client_type"`
	JTI        string    `json:"jti"`
	IAT        int64     `json:"iat"`
	Exp        int64     `json:"exp"`
}

// CreateAccessToken 签发 type=access 的 JWT。scopes 按上游 `_normalize_scopes`
// 去空去重（保序），client_type 原样写入 claims。
func (m *TokenManager) CreateAccessToken(subject string, scopes []string, clientType string, ttl time.Duration) (string, error) {
	if err := validateIssue(subject, clientType, ttl); err != nil {
		return "", err
	}
	jti, err := m.nextJTI()
	if err != nil {
		return "", err
	}
	now := m.now()
	return m.signSession(wireSessionClaims{
		Sub:        subject,
		Type:       TokenTypeAccess,
		ClientType: clientType,
		Scopes:     NormalizeScopes(scopes),
		JTI:        jti,
		IAT:        now.Unix(),
		Exp:        now.Add(ttl).Unix(),
	})
}

// CreateRefreshToken 签发 type=refresh 的 JWT，claim 形状与 access 相同、只差 type。
func (m *TokenManager) CreateRefreshToken(subject string, scopes []string, clientType string, ttl time.Duration) (string, error) {
	if err := validateIssue(subject, clientType, ttl); err != nil {
		return "", err
	}
	jti, err := m.nextJTI()
	if err != nil {
		return "", err
	}
	now := m.now()
	return m.signSession(wireSessionClaims{
		Sub:        subject,
		Type:       TokenTypeRefresh,
		ClientType: clientType,
		Scopes:     NormalizeScopes(scopes),
		JTI:        jti,
		IAT:        now.Unix(),
		Exp:        now.Add(ttl).Unix(),
	})
}

// CreateTOTPChallengeToken 签发 type=totp_challenge 的短期 JWT。
//
// 上游 challenge 不含 scopes；兑换时 scope 由 verify 请求的 client_type 重新授予，
// 不继承 challenge 里的任何授权（见 routers/two_factor.py）。
func (m *TokenManager) CreateTOTPChallengeToken(subject, clientType string, ttl time.Duration) (string, error) {
	if err := validateIssue(subject, clientType, ttl); err != nil {
		return "", err
	}
	jti, err := m.nextJTI()
	if err != nil {
		return "", err
	}
	now := m.now()
	return m.signChallenge(wireChallengeClaims{
		Sub:        subject,
		Type:       TokenTypeTOTPChallenge,
		ClientType: clientType,
		JTI:        jti,
		IAT:        now.Unix(),
		Exp:        now.Add(ttl).Unix(),
	})
}

// ParseAccessToken 校验签名、算法、有效期与 type=access 后返回载荷。
// refresh / challenge 令牌在这里一律以 ErrTokenType 拒绝。
func (m *TokenManager) ParseAccessToken(token string) (SessionClaims, error) {
	return m.parseSession(token, TokenTypeAccess)
}

// ParseRefreshToken 校验签名、算法、有效期与 type=refresh 后返回载荷。
func (m *TokenManager) ParseRefreshToken(token string) (SessionClaims, error) {
	return m.parseSession(token, TokenTypeRefresh)
}

// ParseTOTPChallengeToken 校验签名、算法、有效期与 type=totp_challenge 后返回载荷。
func (m *TokenManager) ParseTOTPChallengeToken(token string) (ChallengeClaims, error) {
	raw, err := m.parsePayload(token)
	if err != nil {
		return ChallengeClaims{}, err
	}
	if err := checkExpectedType(raw, TokenTypeTOTPChallenge); err != nil {
		return ChallengeClaims{}, err
	}
	// challenge 必须没有 scopes 键：带着授权字段的 challenge 说明签发方或调用方用错了类型。
	if _, present := raw["scopes"]; present {
		return ChallengeClaims{}, fmt.Errorf("%w: challenge token must not carry scopes", ErrTokenInvalidClaims)
	}
	iat, exp, err := parseTimes(raw)
	if err != nil {
		return ChallengeClaims{}, err
	}
	subject, err := requiredString(raw, "sub")
	if err != nil {
		return ChallengeClaims{}, err
	}
	clientType, err := requiredString(raw, "client_type")
	if err != nil {
		return ChallengeClaims{}, err
	}
	jti, err := requiredString(raw, "jti")
	if err != nil {
		return ChallengeClaims{}, err
	}
	return ChallengeClaims{
		Subject:    subject,
		ClientType: clientType,
		JTI:        jti,
		IssuedAt:   time.Unix(iat, 0).UTC(),
		ExpiresAt:  time.Unix(exp, 0).UTC(),
	}, nil
}

func (m *TokenManager) parseSession(token string, expected TokenType) (SessionClaims, error) {
	raw, err := m.parsePayload(token)
	if err != nil {
		return SessionClaims{}, err
	}
	if err := checkExpectedType(raw, expected); err != nil {
		return SessionClaims{}, err
	}
	iat, exp, err := parseTimes(raw)
	if err != nil {
		return SessionClaims{}, err
	}
	subject, err := requiredString(raw, "sub")
	if err != nil {
		return SessionClaims{}, err
	}
	clientType, err := requiredString(raw, "client_type")
	if err != nil {
		return SessionClaims{}, err
	}
	jti, err := requiredString(raw, "jti")
	if err != nil {
		return SessionClaims{}, err
	}
	rawScopes, present := raw["scopes"]
	if !present {
		return SessionClaims{}, fmt.Errorf("%w: missing scopes", ErrTokenInvalidClaims)
	}
	var scopes []string
	if err := json.Unmarshal(rawScopes, &scopes); err != nil || scopes == nil {
		return SessionClaims{}, fmt.Errorf("%w: scopes must be an array of strings", ErrTokenInvalidClaims)
	}
	return SessionClaims{
		Subject:    subject,
		ClientType: clientType,
		Scopes:     scopes,
		JTI:        jti,
		IssuedAt:   time.Unix(iat, 0).UTC(),
		ExpiresAt:  time.Unix(exp, 0).UTC(),
	}, nil
}

// parsePayload 完成三段式结构、头部算法、HS256 签名与过期校验，返回已验签的原始 claims。
func (m *TokenManager) parsePayload(token string) (map[string]json.RawMessage, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, ErrTokenMalformed
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: header is not base64url", ErrTokenMalformed)
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerBytes, &header); err != nil || header == nil {
		return nil, fmt.Errorf("%w: header is not a JSON object", ErrTokenMalformed)
	}
	rawAlg, ok := header["alg"]
	if !ok {
		return nil, fmt.Errorf("%w: missing alg", ErrTokenAlg)
	}
	var alg string
	// 只认精确的 HS256：小写变体、"none" 与其它 HMAC/RSA 算法都在验签前拒绝，
	// 避免攻击者用令牌自带的 alg 选择校验方式。
	if err := json.Unmarshal(rawAlg, &alg); err != nil || alg != jwtAlgorithm {
		return nil, ErrTokenAlg
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: signature is not base64url", ErrTokenMalformed)
	}
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, ErrTokenSignature
	}

	// 验签之后再解码 payload，未通过签名的内容不进入 claims 解析。
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: payload is not base64url", ErrTokenMalformed)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payloadBytes, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("%w: payload is not a JSON object", ErrTokenInvalidClaims)
	}
	exp, err := requiredInt64(raw, "exp")
	if err != nil {
		return nil, err
	}
	// 与 PyJWT 的默认 leeway=0 一致：exp <= now 即过期（整秒比较）。
	if exp <= m.now().Unix() {
		return nil, ErrTokenExpired
	}
	return raw, nil
}

func checkExpectedType(raw map[string]json.RawMessage, expected TokenType) error {
	rawType, present := raw["type"]
	if !present {
		return fmt.Errorf("%w: missing type", ErrTokenInvalidClaims)
	}
	var got string
	if err := json.Unmarshal(rawType, &got); err != nil {
		return fmt.Errorf("%w: type must be a string", ErrTokenInvalidClaims)
	}
	if got != string(expected) {
		// 类型值来自已验签的令牌，不含机密；带上期望/实际值便于定位路由混用。
		return fmt.Errorf("%w: got %q, want %q", ErrTokenType, got, expected)
	}
	return nil
}

// parseTimes 读必填的 iat / exp；exp 的有效性已在 parsePayload 里判定。
func parseTimes(raw map[string]json.RawMessage) (iat, exp int64, err error) {
	iat, err = requiredInt64(raw, "iat")
	if err != nil {
		return 0, 0, err
	}
	exp, err = requiredInt64(raw, "exp")
	if err != nil {
		return 0, 0, err
	}
	return iat, exp, nil
}

func requiredString(raw map[string]json.RawMessage, name string) (string, error) {
	value, present := raw[name]
	if !present {
		return "", fmt.Errorf("%w: missing %s", ErrTokenInvalidClaims, name)
	}
	var out string
	if err := json.Unmarshal(value, &out); err != nil || out == "" {
		return "", fmt.Errorf("%w: %s must be a non-empty string", ErrTokenInvalidClaims, name)
	}
	return out, nil
}

func requiredInt64(raw map[string]json.RawMessage, name string) (int64, error) {
	value, present := raw[name]
	if !present {
		return 0, fmt.Errorf("%w: missing %s", ErrTokenInvalidClaims, name)
	}
	var out int64
	// 只接受 JSON 整数秒：字符串、小数与布尔值都视为形状错误，和上游整数字段对齐。
	if err := json.Unmarshal(value, &out); err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer", ErrTokenInvalidClaims, name)
	}
	return out, nil
}

func (m *TokenManager) signSession(claims wireSessionClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("auth: encode claims: %w", err)
	}
	return m.sign(payload), nil
}

func (m *TokenManager) signChallenge(claims wireChallengeClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("auth: encode claims: %w", err)
	}
	return m.sign(payload), nil
}

func (m *TokenManager) sign(payload []byte) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(jwtHeaderHS256))
	body := base64.RawURLEncoding.EncodeToString(payload)
	signingInput := header + "." + body
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(signingInput))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + signature
}

func (m *TokenManager) nextJTI() (string, error) {
	jti, err := m.newJTI()
	if err != nil {
		return "", fmt.Errorf("auth: generate jti: %w", err)
	}
	if jti == "" {
		return "", errors.New("auth: jti generator returned empty id")
	}
	return jti, nil
}

func validateIssue(subject, clientType string, ttl time.Duration) error {
	if subject == "" {
		return ErrEmptySubject
	}
	if clientType == "" {
		return ErrEmptyClientType
	}
	// 少于 1 秒会让 exp 与 iat 落在同一整秒，签出的令牌立刻过期。
	if ttl < time.Second {
		return ErrInvalidTTL
	}
	return nil
}

// newUUID4Hex 生成 32 位小写 hex 的 uuid4，与上游 uuid4().hex 对齐（无连字符）。
func newUUID4Hex() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return hex.EncodeToString(raw[:]), nil
}

// ResolveRefreshPolicy 复刻 /auth/refresh 的纯规则：client_type 只信 app/web（其余回落 app），
// scope 沿用刷新令牌里的非空项；为空时才按 client_type 重新授予默认集合。
//
// 上游把原始 scopes 写回响应、在签发令牌时去重；这里直接返回签发用的去重结果，
// 避免调用方把同一份列表用于响应与令牌时出现两份不一致的 scope。
func ResolveRefreshPolicy(claims SessionClaims) (clientType string, scopes []string) {
	clientType = claims.ClientType
	if clientType != ClientTypeApp && clientType != ClientTypeWeb {
		clientType = ClientTypeApp
	}
	for _, scope := range claims.Scopes {
		if scope != "" {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		scopes = ResolveScopes(clientType)
	}
	return clientType, NormalizeScopes(scopes)
}
