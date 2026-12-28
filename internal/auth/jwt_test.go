package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testSecret = "test-secret-at-least-32-bytes-long!!"

// 真实 PyJWT 向量：Python 3.13.17 + PyJWT 2.10.1
// jwt.encode(payload, testSecret, algorithm="HS256")，当前时间下 jwt.decode 均通过。
// payload 的 iat=1700000000、exp 设为 2100 年，便于测试用固定时钟解析。
const (
	testAccessVector    = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEyMyIsInR5cGUiOiJhY2Nlc3MiLCJjbGllbnRfdHlwZSI6ImFwcCIsInNjb3BlcyI6WyJhcHBfd3JpdGUiXSwianRpIjoiMDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWYiLCJpYXQiOjE3MDAwMDAwMDAsImV4cCI6NDEwMjQ0NDgwMH0.ygfgND4PLQOMvbhYCdM59PZEqjjzq3LJl9cBBpFxHrg"
	testRefreshVector   = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEyMyIsInR5cGUiOiJyZWZyZXNoIiwiY2xpZW50X3R5cGUiOiJ3ZWIiLCJzY29wZXMiOlsid2ViX3JlYWQiLCJ3ZWJfd3JpdGUiLCJvcHNfd3JpdGUiXSwianRpIjoiYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWEiLCJpYXQiOjE3MDAwMDAwMDAsImV4cCI6NDEwMjQ0NDgwMH0.y8iLMabh5t3sIuC3zOMFzM-SlVCBWmD2NPJ56GYdcso"
	testChallengeVector = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEyMyIsInR5cGUiOiJ0b3RwX2NoYWxsZW5nZSIsImNsaWVudF90eXBlIjoid2ViIiwianRpIjoiZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTAiLCJpYXQiOjE3MDAwMDAwMDAsImV4cCI6NDEwMjQ0NTEwMH0.9xflSRr3pXQ294osRxD032yKVYLmLhvPzwl60jG81ow"
)

func mustManager(t *testing.T, secret string, opts ...Option) *TokenManager {
	t.Helper()
	m, err := NewTokenManager(secret, opts...)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	return m
}

func b64(raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// signRaw 用测试密钥给任意头部/载荷签名，用来构造 PyJWT 不会签发但签名合法的畸形令牌。
func signRaw(headerJSON, payloadJSON string) string {
	header := b64(headerJSON)
	payload := b64(payloadJSON)
	return signRawSegments(header, payload)
}

func signRawSegments(header, payload string) string {
	mac := hmac.New(sha256.New, []byte(testSecret))
	_, _ = mac.Write([]byte(header + "." + payload))
	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func testClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

func TestGoldenVectorsMatchPyJWT(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	ttl := time.Duration(4102444800-1700000000) * time.Second
	challengeTTL := time.Duration(4102445100-1700000000) * time.Second

	m := mustManager(t, testSecret,
		WithClock(testClock(now)),
		WithJTIGenerator(func() (string, error) { return "0123456789abcdef0123456789abcdef", nil }),
	)
	access, err := m.CreateAccessToken("user-123", []string{ScopeAppWrite}, ClientTypeApp, ttl)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	if access != testAccessVector {
		t.Fatalf("access token differs from PyJWT vector\n got: %s\nwant: %s", access, testAccessVector)
	}

	m = mustManager(t, testSecret,
		WithClock(testClock(now)),
		WithJTIGenerator(func() (string, error) { return "fedcba9876543210fedcba9876543210", nil }),
	)
	challenge, err := m.CreateTOTPChallengeToken("user-123", ClientTypeWeb, challengeTTL)
	if err != nil {
		t.Fatalf("CreateTOTPChallengeToken: %v", err)
	}
	if challenge != testChallengeVector {
		t.Fatalf("challenge token differs from PyJWT vector\n got: %s\nwant: %s", challenge, testChallengeVector)
	}

	m = mustManager(t, testSecret,
		WithClock(testClock(now)),
		WithJTIGenerator(func() (string, error) { return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil }),
	)
	refresh, err := m.CreateRefreshToken("user-123", []string{ScopeWebRead, ScopeWebWrite, ScopeOpsWrite}, ClientTypeWeb, ttl)
	if err != nil {
		t.Fatalf("CreateRefreshToken: %v", err)
	}
	if refresh != testRefreshVector {
		t.Fatalf("refresh token differs from PyJWT vector\n got: %s\nwant: %s", refresh, testRefreshVector)
	}
}

func TestParseGoldenVectors(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))

	access, err := m.ParseAccessToken(testAccessVector)
	if err != nil {
		t.Fatalf("ParseAccessToken: %v", err)
	}
	if access.Subject != "user-123" || access.ClientType != ClientTypeApp || access.JTI != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected access claims: %+v", access)
	}
	if len(access.Scopes) != 1 || access.Scopes[0] != ScopeAppWrite {
		t.Fatalf("unexpected access scopes: %v", access.Scopes)
	}
	if !access.IssuedAt.Equal(time.Unix(1700000000, 0)) || !access.ExpiresAt.Equal(time.Unix(4102444800, 0)) {
		t.Fatalf("unexpected access times: %v %v", access.IssuedAt, access.ExpiresAt)
	}

	refresh, err := m.ParseRefreshToken(testRefreshVector)
	if err != nil {
		t.Fatalf("ParseRefreshToken: %v", err)
	}
	if refresh.Subject != "user-123" || refresh.ClientType != ClientTypeWeb {
		t.Fatalf("unexpected refresh claims: %+v", refresh)
	}
	if got, want := strings.Join(refresh.Scopes, ","), "web_read,web_write,ops_write"; got != want {
		t.Fatalf("refresh scopes = %q, want %q", got, want)
	}

	challenge, err := m.ParseTOTPChallengeToken(testChallengeVector)
	if err != nil {
		t.Fatalf("ParseTOTPChallengeToken: %v", err)
	}
	if challenge.Subject != "user-123" || challenge.ClientType != ClientTypeWeb || challenge.JTI != "fedcba9876543210fedcba9876543210" {
		t.Fatalf("unexpected challenge claims: %+v", challenge)
	}
	if !challenge.ExpiresAt.Equal(time.Unix(4102445100, 0)) {
		t.Fatalf("unexpected challenge expiry: %v", challenge.ExpiresAt)
	}
}

func TestTokenTypeConfusionRejected(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	tokens := map[TokenType]string{
		TokenTypeAccess:        testAccessVector,
		TokenTypeRefresh:       testRefreshVector,
		TokenTypeTOTPChallenge: testChallengeVector,
	}
	parsers := []struct {
		name    string
		parse   func(string) error
		accepts TokenType
	}{
		{"access", func(tok string) error { _, err := m.ParseAccessToken(tok); return err }, TokenTypeAccess},
		{"refresh", func(tok string) error { _, err := m.ParseRefreshToken(tok); return err }, TokenTypeRefresh},
		{"challenge", func(tok string) error { _, err := m.ParseTOTPChallengeToken(tok); return err }, TokenTypeTOTPChallenge},
	}
	for _, parser := range parsers {
		for kind, token := range tokens {
			err := parser.parse(token)
			if kind == parser.accepts {
				if err != nil {
					t.Errorf("%s parser rejected %s token: %v", parser.name, kind, err)
				}
				continue
			}
			if !errors.Is(err, ErrTokenType) {
				t.Errorf("%s parser on %s token: err = %v, want ErrTokenType", parser.name, kind, err)
			}
		}
	}
}

func TestParseRejectsTamperingAndWrongSecret(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	parts := strings.Split(testAccessVector, ".")

	t.Run("tampered payload", func(t *testing.T) {
		tampered := parts[0] + "." + flipFirstChar(parts[1]) + "." + parts[2]
		if _, err := m.ParseAccessToken(tampered); !errors.Is(err, ErrTokenSignature) {
			t.Fatalf("err = %v, want ErrTokenSignature", err)
		}
	})
	t.Run("tampered signature", func(t *testing.T) {
		tampered := parts[0] + "." + parts[1] + "." + flipFirstChar(parts[2])
		if _, err := m.ParseAccessToken(tampered); !errors.Is(err, ErrTokenSignature) {
			t.Fatalf("err = %v, want ErrTokenSignature", err)
		}
	})
	t.Run("wrong secret", func(t *testing.T) {
		other := mustManager(t, "another-secret-at-least-32-bytes-long!", WithClock(testClock(time.Unix(1700000000, 0).UTC())))
		_, err := other.ParseAccessToken(testAccessVector)
		if !errors.Is(err, ErrTokenSignature) {
			t.Fatalf("err = %v, want ErrTokenSignature", err)
		}
		if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "another-secret") {
			t.Fatalf("error leaks secret: %v", err)
		}
	})
	t.Run("malformed structure", func(t *testing.T) {
		for _, tok := range []string{
			"",
			"only.two",
			"a.b.c.d",
			"." + parts[1] + "." + parts[2],
			parts[0] + ".." + parts[2],
			parts[0] + "." + parts[1] + ".",
			testAccessVector + "=",
			"!!!." + parts[1] + "." + parts[2],
			parts[0] + "." + parts[1] + ".!!!",
		} {
			if _, err := m.ParseAccessToken(tok); !errors.Is(err, ErrTokenMalformed) {
				t.Errorf("token %q: err = %v, want ErrTokenMalformed", tok, err)
			}
		}
	})
	t.Run("invalid signed payload", func(t *testing.T) {
		signed := signRaw(`{"alg":"HS256","typ":"JWT"}`, `{"not":"a token"}`)
		if _, err := m.ParseAccessToken(signed); !errors.Is(err, ErrTokenInvalidClaims) {
			t.Fatalf("err = %v, want ErrTokenInvalidClaims", err)
		}
	})
	t.Run("PAT is not parsed as JWT", func(t *testing.T) {
		pat := PATPrefix + strings.Repeat("x", 43)
		if _, err := m.ParseAccessToken(pat); !errors.Is(err, ErrTokenMalformed) {
			t.Fatalf("err = %v, want ErrTokenMalformed", err)
		}
	})
}

func flipFirstChar(segment string) string {
	if segment[0] == 'A' {
		return "B" + segment[1:]
	}
	return "A" + segment[1:]
}

func TestParseRejectsAlgorithmConfusion(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	validPayload := b64(`{"sub":"u","type":"access","client_type":"app","scopes":["app_write"],"jti":"j","iat":1700000000,"exp":4102444800}`)

	t.Run("none", func(t *testing.T) {
		token := b64(`{"alg":"none","typ":"JWT"}`) + "." + validPayload + ".x"
		if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenAlg) {
			t.Fatalf("err = %v, want ErrTokenAlg", err)
		}
	})
	t.Run("HS512", func(t *testing.T) {
		header := b64(`{"alg":"HS512","typ":"JWT"}`)
		mac := hmac.New(sha512.New, []byte(testSecret))
		_, _ = mac.Write([]byte(header + "." + validPayload))
		token := header + "." + validPayload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenAlg) {
			t.Fatalf("err = %v, want ErrTokenAlg", err)
		}
	})
	t.Run("lowercase alg", func(t *testing.T) {
		token := signRaw(`{"alg":"hs256","typ":"JWT"}`, `{"sub":"u","type":"access","client_type":"app","scopes":["app_write"],"jti":"j","iat":1,"exp":4102444800}`)
		if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenAlg) {
			t.Fatalf("err = %v, want ErrTokenAlg", err)
		}
	})
	t.Run("missing or non-string alg", func(t *testing.T) {
		for _, header := range []string{`{"typ":"JWT"}`, `{"alg":256,"typ":"JWT"}`, `{"alg":null,"typ":"JWT"}`} {
			token := signRaw(header, `{"sub":"u","type":"access","client_type":"app","scopes":["app_write"],"jti":"j","iat":1,"exp":4102444800}`)
			if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenAlg) {
				t.Errorf("header %s: err = %v, want ErrTokenAlg", header, err)
			}
		}
	})
}

func TestExpiryBoundary(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	clock := func() time.Time { return now }
	m := mustManager(t, testSecret, WithClock(clock),
		WithJTIGenerator(func() (string, error) { return "0123456789abcdef0123456789abcdef", nil }),
	)
	token, err := m.CreateAccessToken("user-1", []string{ScopeAppWrite}, ClientTypeApp, time.Hour)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}

	now = time.Unix(1700003599, 0).UTC()
	if _, err := m.ParseAccessToken(token); err != nil {
		t.Fatalf("token should still be valid one second before exp: %v", err)
	}
	now = time.Unix(1700003600, 0).UTC()
	if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("at exp: err = %v, want ErrTokenExpired", err)
	}
	now = time.Unix(1700003601, 0).UTC()
	if _, err := m.ParseAccessToken(token); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("after exp: err = %v, want ErrTokenExpired", err)
	}
}

func TestClaimShapeValidation(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	base := map[string]any{
		"sub": "user-1", "type": "access", "client_type": "app",
		"scopes": []string{"app_write"}, "jti": "j", "iat": 1700000000, "exp": 4102444800,
	}
	marshal := func(v map[string]any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return signRaw(`{"alg":"HS256","typ":"JWT"}`, string(raw))
	}
	clone := func() map[string]any {
		out := make(map[string]any, len(base))
		maps.Copy(out, base)
		return out
	}

	valid := marshal(clone())
	claims, err := m.ParseAccessToken(valid)
	if err != nil {
		t.Fatalf("base claim set rejected: %v", err)
	}
	if !claims.IssuedAt.Equal(time.Unix(1700000000, 0)) || !claims.ExpiresAt.Equal(time.Unix(4102444800, 0)) {
		t.Fatalf("times = %v %v", claims.IssuedAt, claims.ExpiresAt)
	}

	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   error
	}{
		{"missing sub", func(v map[string]any) { delete(v, "sub") }, ErrTokenInvalidClaims},
		{"empty sub", func(v map[string]any) { v["sub"] = "" }, ErrTokenInvalidClaims},
		{"numeric sub", func(v map[string]any) { v["sub"] = 7 }, ErrTokenInvalidClaims},
		{"missing type", func(v map[string]any) { delete(v, "type") }, ErrTokenInvalidClaims},
		{"numeric type", func(v map[string]any) { v["type"] = 1 }, ErrTokenInvalidClaims},
		{"wrong type", func(v map[string]any) { v["type"] = "refresh" }, ErrTokenType},
		{"missing client_type", func(v map[string]any) { delete(v, "client_type") }, ErrTokenInvalidClaims},
		{"empty client_type", func(v map[string]any) { v["client_type"] = "" }, ErrTokenInvalidClaims},
		{"missing jti", func(v map[string]any) { delete(v, "jti") }, ErrTokenInvalidClaims},
		{"empty jti", func(v map[string]any) { v["jti"] = "" }, ErrTokenInvalidClaims},
		{"missing iat", func(v map[string]any) { delete(v, "iat") }, ErrTokenInvalidClaims},
		{"string iat", func(v map[string]any) { v["iat"] = "1700000000" }, ErrTokenInvalidClaims},
		{"missing exp", func(v map[string]any) { delete(v, "exp") }, ErrTokenInvalidClaims},
		{"string exp", func(v map[string]any) { v["exp"] = "4102444800" }, ErrTokenInvalidClaims},
		{"fractional exp", func(v map[string]any) { v["exp"] = 4102444800.5 }, ErrTokenInvalidClaims},
		{"missing scopes", func(v map[string]any) { delete(v, "scopes") }, ErrTokenInvalidClaims},
		{"null scopes", func(v map[string]any) { v["scopes"] = nil }, ErrTokenInvalidClaims},
		{"string scopes", func(v map[string]any) { v["scopes"] = "app_write" }, ErrTokenInvalidClaims},
		{"non-string scope element", func(v map[string]any) { v["scopes"] = []any{"app_write", 1} }, ErrTokenInvalidClaims},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := clone()
			tc.mutate(payload)
			_, err := m.ParseAccessToken(marshal(payload))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("unknown extra claim is ignored", func(t *testing.T) {
		payload := clone()
		payload["future_claim"] = "x"
		if _, err := m.ParseAccessToken(marshal(payload)); err != nil {
			t.Fatalf("extra claim rejected: %v", err)
		}
	})
	t.Run("empty scope list is valid", func(t *testing.T) {
		payload := clone()
		payload["scopes"] = []string{}
		claims, err := m.ParseAccessToken(marshal(payload))
		if err != nil {
			t.Fatalf("empty scopes rejected: %v", err)
		}
		if claims.Scopes == nil || len(claims.Scopes) != 0 {
			t.Fatalf("scopes = %#v, want non-nil empty slice", claims.Scopes)
		}
	})
}

func TestChallengeClaimShapeValidation(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	base := map[string]any{
		"sub": "user-1", "type": "totp_challenge", "client_type": "web",
		"jti": "j", "iat": 1700000000, "exp": 4102445100,
	}
	marshal := func(v map[string]any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return signRaw(`{"alg":"HS256","typ":"JWT"}`, string(raw))
	}
	if _, err := m.ParseTOTPChallengeToken(marshal(base)); err != nil {
		t.Fatalf("valid challenge rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   error
	}{
		{"missing sub", func(v map[string]any) { delete(v, "sub") }, ErrTokenInvalidClaims},
		{"missing client_type", func(v map[string]any) { delete(v, "client_type") }, ErrTokenInvalidClaims},
		{"missing jti", func(v map[string]any) { delete(v, "jti") }, ErrTokenInvalidClaims},
		{"missing iat", func(v map[string]any) { delete(v, "iat") }, ErrTokenInvalidClaims},
		{"missing exp", func(v map[string]any) { delete(v, "exp") }, ErrTokenInvalidClaims},
		{"wrong type", func(v map[string]any) { v["type"] = "access" }, ErrTokenType},
		{"scopes present", func(v map[string]any) { v["scopes"] = []string{"app_write"} }, ErrTokenInvalidClaims},
		{"null scopes present", func(v map[string]any) { v["scopes"] = nil }, ErrTokenInvalidClaims},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := make(map[string]any, len(base))
			maps.Copy(payload, base)
			tc.mutate(payload)
			_, err := m.ParseTOTPChallengeToken(marshal(payload))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCreateValidatesIssuerInputs(t *testing.T) {
	if _, err := NewTokenManager(""); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("empty secret: err = %v, want ErrEmptySecret", err)
	}
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))

	if _, err := m.CreateAccessToken("", nil, ClientTypeApp, time.Hour); !errors.Is(err, ErrEmptySubject) {
		t.Errorf("empty subject: err = %v", err)
	}
	if _, err := m.CreateAccessToken("u", nil, "", time.Hour); !errors.Is(err, ErrEmptyClientType) {
		t.Errorf("empty client_type: err = %v", err)
	}
	for _, ttl := range []time.Duration{0, -time.Second, 999 * time.Millisecond} {
		if _, err := m.CreateAccessToken("u", nil, ClientTypeApp, ttl); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("ttl %v: err = %v, want ErrInvalidTTL", ttl, err)
		}
		if _, err := m.CreateRefreshToken("u", nil, ClientTypeApp, ttl); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("refresh ttl %v: err = %v, want ErrInvalidTTL", ttl, err)
		}
		if _, err := m.CreateTOTPChallengeToken("u", ClientTypeApp, ttl); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("challenge ttl %v: err = %v, want ErrInvalidTTL", ttl, err)
		}
	}

	boom := errors.New("entropy source failed")
	failing := mustManager(t, testSecret, WithJTIGenerator(func() (string, error) { return "", boom }))
	if _, err := failing.CreateAccessToken("u", nil, ClientTypeApp, time.Hour); !errors.Is(err, boom) {
		t.Errorf("jti generator error not propagated: %v", err)
	}
	emptyJTI := mustManager(t, testSecret, WithJTIGenerator(func() (string, error) { return "", nil }))
	if _, err := emptyJTI.CreateAccessToken("u", nil, ClientTypeApp, time.Hour); err == nil {
		t.Error("empty jti should be rejected")
	}
}

func TestCreatedTokenShapeAndClaims(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 750000000).UTC())))
	access, err := m.CreateAccessToken("user-1", []string{"", ScopeAppWrite, ScopeAppWrite, ScopeWebRead}, ClientTypeApp, 90*time.Minute)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	claims, err := m.ParseAccessToken(access)
	if err != nil {
		t.Fatalf("ParseAccessToken: %v", err)
	}
	if claims.Subject != "user-1" || claims.ClientType != ClientTypeApp {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if got, want := strings.Join(claims.Scopes, ","), "app_write,web_read"; got != want {
		t.Fatalf("scopes = %q, want %q", got, want)
	}
	if !claims.IssuedAt.Equal(time.Unix(1700000000, 0)) || !claims.ExpiresAt.Equal(time.Unix(1700005400, 0)) {
		t.Fatalf("times = %v %v", claims.IssuedAt, claims.ExpiresAt)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(claims.JTI) {
		t.Fatalf("jti %q is not uuid4 hex", claims.JTI)
	}
	if claims.JTI[12] != '4' || !strings.ContainsRune("89ab", rune(claims.JTI[16])) {
		t.Fatalf("jti %q is not uuid4 (version/variant bits)", claims.JTI)
	}

	// 头部与载荷的键集合必须与上游一致，不夹带 scopes 之外的自定义字段。
	header, payload := decodeSegments(t, access)
	if len(header) != 2 || header["alg"] != "HS256" || header["typ"] != "JWT" {
		t.Fatalf("unexpected header: %v", header)
	}
	for _, key := range []string{"sub", "type", "client_type", "scopes", "jti", "iat", "exp"} {
		if _, ok := payload[key]; !ok {
			t.Errorf("access payload missing %q", key)
		}
	}
	if len(payload) != 7 {
		t.Fatalf("access payload keys = %v, want exactly 7 claims", payload)
	}

	challenge, err := m.CreateTOTPChallengeToken("user-1", ClientTypeWeb, 5*time.Minute)
	if err != nil {
		t.Fatalf("CreateTOTPChallengeToken: %v", err)
	}
	_, challengePayload := decodeSegments(t, challenge)
	if _, ok := challengePayload["scopes"]; ok {
		t.Fatal("challenge payload must not contain scopes")
	}
	if len(challengePayload) != 6 || challengePayload["type"] != string(TokenTypeTOTPChallenge) {
		t.Fatalf("unexpected challenge payload: %v", challengePayload)
	}

	noScopes, err := m.CreateAccessToken("user-1", nil, ClientTypeWeb, time.Hour)
	if err != nil {
		t.Fatalf("CreateAccessToken nil scopes: %v", err)
	}
	parsed, err := m.ParseAccessToken(noScopes)
	if err != nil {
		t.Fatalf("ParseAccessToken nil scopes: %v", err)
	}
	if parsed.Scopes == nil || len(parsed.Scopes) != 0 {
		t.Fatalf("nil scopes should encode as [] and parse non-nil: %#v", parsed.Scopes)
	}

	// 默认生成器两次签发必须得到不同 jti。
	realClock := mustManager(t, testSecret)
	first, err := realClock.CreateAccessToken("u", []string{ScopeAppWrite}, ClientTypeApp, time.Hour)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	second, err := realClock.CreateAccessToken("u", []string{ScopeAppWrite}, ClientTypeApp, time.Hour)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	a, err := realClock.ParseAccessToken(first)
	if err != nil {
		t.Fatalf("ParseAccessToken: %v", err)
	}
	b, err := realClock.ParseAccessToken(second)
	if err != nil {
		t.Fatalf("ParseAccessToken: %v", err)
	}
	if a.JTI == b.JTI {
		t.Fatal("default jti generator repeated itself")
	}
}

func decodeSegments(t *testing.T, token string) (map[string]any, map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d segments", len(parts))
	}
	decode := func(segment string) map[string]any {
		raw, err := base64.RawURLEncoding.DecodeString(segment)
		if err != nil {
			t.Fatalf("decode segment: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal segment: %v", err)
		}
		return out
	}
	return decode(parts[0]), decode(parts[1])
}

func TestResolveRefreshPolicy(t *testing.T) {
	cases := []struct {
		name           string
		claims         SessionClaims
		wantClientType string
		wantScopes     string
	}{
		{
			name:           "app token keeps scopes",
			claims:         SessionClaims{ClientType: ClientTypeApp, Scopes: []string{ScopeAppWrite}},
			wantClientType: ClientTypeApp,
			wantScopes:     "app_write",
		},
		{
			name:           "web token keeps three scopes",
			claims:         SessionClaims{ClientType: ClientTypeWeb, Scopes: []string{ScopeWebRead, ScopeWebWrite, ScopeOpsWrite}},
			wantClientType: ClientTypeWeb,
			wantScopes:     "web_read,web_write,ops_write",
		},
		{
			name:           "unknown client_type falls back to app but keeps signed scopes",
			claims:         SessionClaims{ClientType: "desktop", Scopes: []string{ScopeWebRead}},
			wantClientType: ClientTypeApp,
			wantScopes:     "web_read",
		},
		{
			name:           "case-sensitive web check falls back to app defaults",
			claims:         SessionClaims{ClientType: "WEB"},
			wantClientType: ClientTypeApp,
			wantScopes:     "app_write",
		},
		{
			name:           "empty client_type falls back to app defaults",
			claims:         SessionClaims{},
			wantClientType: ClientTypeApp,
			wantScopes:     "app_write",
		},
		{
			name:           "web without scopes gets web defaults",
			claims:         SessionClaims{ClientType: ClientTypeWeb},
			wantClientType: ClientTypeWeb,
			wantScopes:     "web_read,web_write,ops_write",
		},
		{
			name:           "empty strings drop and duplicates collapse in order",
			claims:         SessionClaims{ClientType: ClientTypeWeb, Scopes: []string{"", ScopeWebWrite, "", ScopeWebRead, ScopeWebWrite}},
			wantClientType: ClientTypeWeb,
			wantScopes:     "web_write,web_read",
		},
		{
			name:           "only empty scopes falls back to defaults",
			claims:         SessionClaims{ClientType: ClientTypeWeb, Scopes: []string{"", ""}},
			wantClientType: ClientTypeWeb,
			wantScopes:     "web_read,web_write,ops_write",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientType, scopes := ResolveRefreshPolicy(tc.claims)
			if clientType != tc.wantClientType {
				t.Errorf("clientType = %q, want %q", clientType, tc.wantClientType)
			}
			if got := strings.Join(scopes, ","); got != tc.wantScopes {
				t.Errorf("scopes = %q, want %q", got, tc.wantScopes)
			}
			if scopes == nil {
				t.Error("scopes must be non-nil")
			}
		})
	}
}

func TestRefreshPolicyFromIssuedToken(t *testing.T) {
	m := mustManager(t, testSecret, WithClock(testClock(time.Unix(1700000000, 0).UTC())))
	token, err := m.CreateRefreshToken("user-9", []string{ScopeWebWrite, ScopeWebRead}, ClientTypeWeb, 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateRefreshToken: %v", err)
	}
	claims, err := m.ParseRefreshToken(token)
	if err != nil {
		t.Fatalf("ParseRefreshToken: %v", err)
	}
	clientType, scopes := ResolveRefreshPolicy(claims)
	if claims.Subject != "user-9" || clientType != ClientTypeWeb {
		t.Fatalf("unexpected refresh grant: subject=%q clientType=%q", claims.Subject, clientType)
	}
	if got, want := strings.Join(scopes, ","), "web_write,web_read"; got != want {
		t.Fatalf("scopes = %q, want %q", got, want)
	}
}
