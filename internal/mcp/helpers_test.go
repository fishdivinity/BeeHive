package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	testPATRead     = "bcmcp_test_read_token_0001"
	testPATWrite    = "bcmcp_test_write_token_0002"
	testPATRevoked  = "bcmcp_test_revoked_token_0003"
	testPATExpired  = "bcmcp_test_expired_token_0004"
	testPATDisabled = "bcmcp_test_disabled_token_0005"
	testNowText     = "2026-12-21 12:00:00.000000"
)

// newTestStore 建真实 SQLite 测试库并种 u1(启用)/u2(禁用)、账本与各状态 PAT。
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/beehive.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	seed := []string{
		`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u1','u1@example.com','x',0,1,'` + testNowText + `')`,
		`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u2','u2@example.com','x',0,0,'` + testNowText + `')`,
		`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			VALUES ('l1','u1','ext-l1','Book','CNY',1,'` + testNowText + `')`,
		patInsertSQL("p-read", "u1", "Read", testPATRead, `["mcp:read"]`, "NULL", "NULL"),
		patInsertSQL("p-rw", "u1", "Claude", testPATWrite, `["mcp:read","mcp:write"]`, "NULL", "NULL"),
		patInsertSQL("p-revoked", "u1", "Revoked", testPATRevoked, `["mcp:read"]`, "NULL", "'2026-12-01 00:00:00.000000'"),
		patInsertSQL("p-expired", "u1", "Expired", testPATExpired, `["mcp:read"]`, "'2026-01-01 00:00:00.000000'", "NULL"),
		patInsertSQL("p-disabled", "u2", "Disabled", testPATDisabled, `["mcp:read"]`, "NULL", "NULL"),
	}
	for _, stmt := range seed {
		if _, err := st.DB().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	return st
}

func patInsertSQL(id, userID, name, token, scopes, expiresAt, revokedAt string) string {
	return `INSERT INTO personal_access_tokens(id,user_id,name,token_hash,prefix,scopes_json,expires_at,revoked_at,created_at)
		VALUES ('` + id + `','` + userID + `','` + name + `','` + auth.HashToken(token) + `','` +
		token[:14] + `','` + scopes + `',` + expiresAt + `,` + revokedAt + `,'` + testNowText + `')`
}

// fakeAuthenticator 是可注入的 PAT 认证结果：按 token 返回预设 AuthContext/错误。
type fakeAuthenticator struct {
	mu      sync.Mutex
	results map[string]*AuthContext
	errs    map[string]error
	calls   []string
}

func (f *fakeAuthenticator) Authenticate(_ context.Context, token, clientIP string) (*AuthContext, error) {
	f.mu.Lock()
	f.calls = append(f.calls, token)
	f.mu.Unlock()
	if err, ok := f.errs[token]; ok {
		return nil, err
	}
	if authCtx, ok := f.results[token]; ok {
		clone := *authCtx
		clone.ClientIP = clientIP
		return &clone, nil
	}
	return nil, &AuthError{Status: http.StatusUnauthorized, Message: "Invalid token"}
}

func newFakeAuthenticator() *fakeAuthenticator {
	return &fakeAuthenticator{
		results: map[string]*AuthContext{
			testPATRead: {
				UserID:    "u1",
				Scopes:    map[string]struct{}{ScopeMCPRead: {}},
				PATID:     "p-read",
				PATPrefix: testPATRead[:14],
				PATName:   "Read",
			},
			testPATWrite: {
				UserID:    "u1",
				Scopes:    map[string]struct{}{ScopeMCPRead: {}, ScopeMCPWrite: {}},
				PATID:     "p-rw",
				PATPrefix: testPATWrite[:14],
				PATName:   "Claude",
			},
		},
	}
}

type testEnv struct {
	svc *Service
	st  *store.Store
}

// newProtocolEnv 用真实 store + 可注入 fake 认证 + 可注入业务 handler 建服务。
func newProtocolEnv(t *testing.T, configure func(*Options)) *testEnv {
	t.Helper()
	st := newTestStore(t)
	opts := Options{
		Store:         st,
		Authenticator: newFakeAuthenticator(),
		ServerVersion: "test-version",
	}
	if configure != nil {
		configure(&opts)
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{svc: svc, st: st}
}

type rawResponse struct {
	status int
	header http.Header
	body   []byte
}

func (r rawResponse) text() string { return string(r.body) }

func (r rawResponse) json(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(r.body, &doc); err != nil {
		t.Fatalf("response not JSON: %v body=%q", err, string(r.body))
	}
	return doc
}

func doRaw(t *testing.T, client *http.Client, baseURL, method, path, token string, payload any, headers map[string]string) rawResponse {
	t.Helper()
	var body io.Reader
	switch v := payload.(type) {
	case nil:
	case []byte:
		body = bytes.NewReader(v)
	case string:
		body = bytes.NewBufferString(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, baseURL+path, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return rawResponse{status: resp.StatusCode, header: resp.Header, body: raw}
}

func rpcRequest(id int, method string, params any) map[string]any {
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	return msg
}

// initializeRaw 发送 initialize 请求（默认协议 2025-06-18）。
func initializeRaw(t *testing.T, client *http.Client, baseURL, token, protocolVersion string) rawResponse {
	t.Helper()
	return doRaw(t, client, baseURL, http.MethodPost, "/mcp", token,
		rpcRequest(1, "initialize", map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
		}), nil)
}

// jsonDeepEqual 记录带时间的测试辅助。
func jsonDeepEqualJSON(t *testing.T, a, b any) bool {
	t.Helper()
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	var x, y any
	_ = json.Unmarshal(ra, &x)
	_ = json.Unmarshal(rb, &y)
	return jsonEqual(x, y)
}

func jsonEqual(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			other, ok := bv[k]
			if !ok || !jsonEqual(v, other) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}

func readGoldenToolsDoc() ([]json.RawMessage, error) {
	raw, err := os.ReadFile("testdata/golden/tools_golden.json")
	if err != nil {
		return nil, err
	}
	var doc struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc.Result.Tools, nil
}

var _ = time.Now
