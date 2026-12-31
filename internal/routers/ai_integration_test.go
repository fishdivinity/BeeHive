package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/store"
)

type aiIndexChunk struct {
	id      int
	content string
	path    string
	title   string
	section string
	url     string
	vector  []float32
}

func makeAIIndexBytes(t *testing.T, chunks []aiIndexChunk) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE chunks (
		id INTEGER PRIMARY KEY, content TEXT NOT NULL, doc_path TEXT NOT NULL,
		doc_title TEXT, section TEXT, url TEXT, vector BLOB NOT NULL);
		CREATE VIRTUAL TABLE chunks_fts USING fts5(content, doc_title, section, tokenize='trigram');
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`); err != nil {
		t.Fatalf("create index schema: %v", err)
	}
	for _, c := range chunks {
		vec := make([]byte, len(c.vector)*4)
		for i, f := range c.vector {
			binary.LittleEndian.PutUint32(vec[i*4:], math.Float32bits(f))
		}
		if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks (id, content, doc_path, doc_title, section, url, vector) VALUES (?,?,?,?,?,?,?)`,
			c.id, c.content, c.path, c.title, c.section, c.url, vec); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks_fts(rowid, content, doc_title, section) VALUES (?,?,?,?)`,
			c.id, c.content, c.title, c.section); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO meta VALUES ('dim','2'),('embedding_model','test-model'),('build_time','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func defaultAIIndexChunks() []aiIndexChunk {
	return []aiIndexChunk{
		{id: 1, content: "编辑交易通用说明", path: "record/edit.md", title: "交易记录", section: "编辑交易", url: "https://example.test/1", vector: []float32{1, 0}},
		{id: 2, content: "长按要删除的附件图片并确认删除。", path: "record/attachment.md", title: "交易附件", section: "删除附件", url: "https://example.test/2", vector: []float32{0, 1}},
	}
}

type aiTestEnvOptions struct {
	mutateConfig     func(*config.Config)
	mutateAI         func(*ai.Options)
	ragFetch         ragdocs.FetchFunc
	emptyIndex       bool
	embeddingBaseURL string
	embeddingKey     string
}

type aiTestEnv struct {
	t        *testing.T
	app      *fiber.App
	auth     *Auth
	store    *store.Store
	hub      *WSHub
	write    *Write
	cfg      *config.Config
	rag      *ragdocs.Service
	aiSvc    *ai.Service
	now      time.Time
	bundled  string
	cacheDir string
}

func newAITestEnv(t *testing.T, opts aiTestEnvOptions) *aiTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := writeTestConfig(t)
	cfg.RAGIndexCacheDir = filepath.Join(root, "rag-cache")
	cfg.AttachmentStorageDir = filepath.Join(root, "attachments")
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if opts.mutateConfig != nil {
		opts.mutateConfig(cfg)
	}
	st, err := store.Open(context.Background(), filepath.Join(root, "ai-http.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	env := &aiTestEnv{t: t, store: st, cfg: cfg, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	nowFn := func() time.Time { return env.now }
	bundled := filepath.Join(root, "bundled")
	env.bundled = bundled
	env.cacheDir = cfg.RAGIndexCacheDir
	if !opts.emptyIndex {
		if err := os.MkdirAll(bundled, 0o755); err != nil {
			t.Fatal(err)
		}
		zh := makeAIIndexBytes(t, defaultAIIndexChunks())
		en := makeAIIndexBytes(t, []aiIndexChunk{
			{id: 3, content: "Long press an attachment to delete it.", path: "record/attachment.md", title: "Attachments", section: "Delete attachment", url: "https://example.test/en/3", vector: []float32{0, 1}},
		})
		if err := os.WriteFile(filepath.Join(bundled, "docs-index.zh.sqlite"), zh, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundled, "docs-index.en.sqlite"), en, 0o644); err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(bundled, 0o755); err != nil {
		t.Fatal(err)
	}
	fetch := opts.ragFetch
	if fetch == nil {
		fetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("offline test fetch") }
	}
	ragSvc, err := ragdocs.New(ragdocs.Options{
		CacheDir:       env.cacheDir,
		BundledDir:     bundled,
		EmbeddingModel: "test-model",
		Fetch:          fetch,
		Now:            nowFn,
	})
	if err != nil {
		t.Fatalf("ragdocs: %v", err)
	}
	env.rag = ragSvc
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: nowFn, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	hub := NewWSHub(nil)
	writeSvc, err := NewWrite(authSvc, hub)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	embedKey := opts.embeddingKey
	if embedKey == "" && !opts.emptyIndex {
		// 允许显式空 key 测试：以 embeddingBaseURL 是否设置区分。
		if opts.embeddingBaseURL != "" {
			embedKey = ""
		} else {
			embedKey = "emb-key"
		}
	}
	aiOpts := ai.Options{
		Store:                     st,
		RAG:                       ragSvc,
		Clock:                     nowFn,
		ImageCache:                writeSvc.ImageCache(),
		EmbeddingBaseURL:          opts.embeddingBaseURL,
		EmbeddingAPIKey:           embedKey,
		EmbeddingModel:            "test-model",
		EmbeddingTimeout:          2 * time.Second,
		AIDomesticOnly:            cfg.AIDomesticOnly,
		AIPrivateNetworkAllowlist: cfg.AIPrivateNetworkAllowlist,
	}
	if opts.mutateAI != nil {
		opts.mutateAI(&aiOpts)
	}
	aiSvc := ai.New(aiOpts)
	env.aiSvc = aiSvc
	app, _, err := Build(Options{
		Config: cfg,
		Auth:   authSvc,
		Write:  writeSvc,
		WSHub:  hub,
		RAG:    ragSvc,
		AI:     aiSvc,
		Probes: Probes{Config: cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	env.app = app
	env.auth = authSvc
	env.hub = hub
	env.write = writeSvc
	return env
}

func (e *aiTestEnv) register(email, clientType string) (string, string) {
	e.t.Helper()
	token, _ := syncRegister(e.t, e.app, email, clientType)
	u, err := e.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", email, err)
	}
	return token, u.ID
}

func (e *aiTestEnv) tokenFor(userID string, scopes []string, clientType string) string {
	e.t.Helper()
	tok, err := e.auth.tokens.CreateAccessToken(userID, scopes, clientType, time.Hour)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *aiTestEnv) setAIConfig(userID string, content map[string]any) {
	e.t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.DB().ExecContext(context.Background(), `INSERT INTO user_profiles (user_id, ai_config_json, updated_at)
		VALUES (?, ?, '2026-01-01 00:00:00.000000')
		ON CONFLICT(user_id) DO UPDATE SET ai_config_json = excluded.ai_config_json`, userID, string(raw)); err != nil {
		e.t.Fatalf("set ai config: %v", err)
	}
}

func (e *aiTestEnv) createLedger(token, externalID, name, currency string) {
	e.t.Helper()
	status, _, raw := authRequest(e.t, e.app, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": externalID, "ledger_name": name, "currency": currency,
	}, bearer(token))
	if status != http.StatusOK {
		e.t.Fatalf("create ledger %s: %d %s", externalID, status, raw)
	}
}

func aiConfigFor(baseURL string, extra map[string]any) map[string]any {
	cfg := map[string]any{
		"binding": map[string]any{"textProviderId": "p1", "visionProviderId": "p1"},
		"providers": []any{map[string]any{
			"id": "p1", "name": "Fake", "apiKey": "pk", "baseUrl": baseURL,
			"textModel": "text-model", "visionModel": "vision-model",
		}},
	}
	maps.Copy(cfg, extra)
	return cfg
}

// ---- 模拟 AI 上游 ----

type fakeAIRecord struct {
	Method      string
	Path        string
	ContentType string
	Header      http.Header
	Body        []byte
}

type fakeAIServer struct {
	t       *testing.T
	URL     string
	server  *httptest.Server
	mu      sync.Mutex
	records []fakeAIRecord
	handle  func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newFakeAIServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body []byte)) *fakeAIServer {
	t.Helper()
	f := &fakeAIServer{t: t, handle: handle}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		f.records = append(f.records, fakeAIRecord{
			Method: r.Method, Path: r.URL.Path, ContentType: r.Header.Get("Content-Type"),
			Header: r.Header.Clone(), Body: body,
		})
		h := f.handle
		f.mu.Unlock()
		if h != nil {
			h(w, r, body)
			return
		}
		http.NotFound(w, r)
	}))
	f.URL = f.server.URL
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAIServer) setHandler(handle func(w http.ResponseWriter, r *http.Request, body []byte)) {
	f.mu.Lock()
	f.handle = handle
	f.mu.Unlock()
}

func (f *fakeAIServer) requests(path string) []fakeAIRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeAIRecord
	for _, rec := range f.records {
		if path == "" || rec.Path == path {
			out = append(out, rec)
		}
	}
	return out
}

func (f *fakeAIServer) reset() {
	f.mu.Lock()
	f.records = nil
	f.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeChatContent(w http.ResponseWriter, content string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
	})
}

func writeChatStream(w http.ResponseWriter, deltas []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, d := range deltas {
		raw, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": d}}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func parseDataSSE(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var out []map[string]any
	for chunk := range strings.SplitSeq(text, "\n\n") {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		for line := range strings.SplitSeq(chunk, "\n") {
			if strings.HasPrefix(line, "data: ") {
				var m map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
					t.Fatalf("bad data SSE frame %q: %v", line, err)
				}
				out = append(out, m)
			}
		}
	}
	return out
}

func errorBody(t *testing.T, resp importHTTPResponse) map[string]any {
	t.Helper()
	return parseJSONMap(t, resp.body)
}

func TestAIStatusScopeMatrixAndSharedRAG(t *testing.T) {
	fetchCalls := 0
	fetchMode := "error"
	var zhBytes, enBytes []byte
	fetch := func(_ context.Context, filename string) ([]byte, error) {
		fetchCalls++
		switch fetchMode {
		case "hash":
			if filename == "docs-index.hash" {
				return []byte("remotehash\n"), nil
			}
			return nil, fmt.Errorf("unexpected fetch %s", filename)
		case "full":
			switch filename {
			case "docs-index.hash":
				return []byte("h-new\n"), nil
			case "docs-index.zh.sqlite":
				return zhBytes, nil
			case "docs-index.en.sqlite":
				return enBytes, nil
			}
		}
		return nil, errors.New("offline test fetch")
	}
	env := newAITestEnv(t, aiTestEnvOptions{ragFetch: fetch})
	zhBytes = makeAIIndexBytes(t, defaultAIIndexChunks())
	enBytes = makeAIIndexBytes(t, []aiIndexChunk{
		{id: 3, content: "Long press an attachment to delete it.", path: "record/attachment.md", title: "Attachments", section: "Delete attachment", url: "https://example.test/en/3", vector: []float32{0, 1}},
	})
	token, userID := env.register("ai-status@example.com", "web")
	resp := appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status", token, nil, "", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("status = %d %s", resp.status, resp.body)
	}
	body := errorBody(t, resp)
	if len(body) != 9 {
		t.Fatalf("status keys = %v", body)
	}
	if body["source"] != "bundled-image" || body["embedding_model"] != "test-model" || body["corpus_hash"] != nil ||
		body["is_latest"] != nil || body["last_error"] != nil {
		t.Fatalf("status body = %v", body)
	}
	langs := body["languages"].(map[string]any)
	zh := langs["zh"].(map[string]any)
	en := langs["en"].(map[string]any)
	if zh["chunk_count"].(float64) != 2 || zh["dim"].(float64) != 2 || en["chunk_count"].(float64) != 1 {
		t.Fatalf("languages = %v", langs)
	}
	if fetchCalls != 0 {
		t.Fatalf("check_latest=false should not fetch, calls=%d", fetchCalls)
	}
	// check_latest=true：远端 hash 与本地不同 → is_latest false；失败仍 200。
	fetchMode = "hash"
	resp = appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status?check_latest=true", token, nil, "", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("check_latest = %d %s", resp.status, resp.body)
	}
	body = errorBody(t, resp)
	if body["remote_corpus_hash"] != "remotehash" || body["is_latest"] != false || body["last_checked_at"] == nil {
		t.Fatalf("check_latest body = %v", body)
	}
	if fetchCalls != 1 {
		t.Fatalf("check_latest fetch calls = %d", fetchCalls)
	}
	resp = appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status?check_latest=1", token, nil, "", nil)
	body = errorBody(t, resp)
	if body["remote_corpus_hash"] != "remotehash" {
		t.Fatalf("check_latest=1 body = %v", body)
	}
	// 非法 bool → 422。
	bad := appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status?check_latest=maybe", token, nil, "", nil)
	if bad.status != http.StatusUnprocessableEntity {
		t.Fatalf("bad bool = %d %s", bad.status, bad.body)
	}
	// Admin 共享同一 ragdocs 实例：状态一致；admin refresh 后 AI 状态同步变化。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin = 1 WHERE id = ?`, userID); err != nil {
		t.Fatal(err)
	}
	opsToken := env.tokenFor(userID, []string{"ops_write"}, "web")
	adminStatus := appRequest(t, env.app, http.MethodGet, "/api/v1/admin/rag/status", opsToken, nil, "", nil)
	if adminStatus.status != http.StatusOK {
		t.Fatalf("admin rag status = %d %s", adminStatus.status, adminStatus.body)
	}
	adminBody := errorBody(t, adminStatus)
	if adminBody["source"] != "bundled-image" {
		t.Fatalf("admin rag status body = %v", adminBody)
	}
	fetchMode = "full"
	refresh := appRequest(t, env.app, http.MethodPost, "/api/v1/admin/rag/refresh", opsToken, nil, "", nil)
	if refresh.status != http.StatusOK {
		t.Fatalf("admin rag refresh = %d %s", refresh.status, refresh.body)
	}
	refreshBody := errorBody(t, refresh)
	if refreshBody["source"] != "runtime-cache" || refreshBody["corpus_hash"] != "h-new" {
		t.Fatalf("refresh body = %v", refreshBody)
	}
	aiAfter := errorBody(t, appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status", token, nil, "", nil))
	if aiAfter["source"] != "runtime-cache" || aiAfter["corpus_hash"] != "h-new" {
		t.Fatalf("AI status did not observe admin refresh (shared ragdocs): %v", aiAfter)
	}

	// Scope / PAT / 未认证矩阵。
	readToken := env.tokenFor(userID, []string{"web_read"}, "web")
	appToken := env.tokenFor(userID, []string{"app_write"}, "app")
	patStatus, patBody, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "ai-pat", "scopes": []string{"mcp:read"}}, bearer(token))
	if patStatus != http.StatusCreated {
		t.Fatalf("create PAT = %d %v", patStatus, patBody)
	}
	patToken := patBody["token"].(string)
	// status：web_read 允许。
	if st := appRequest(t, env.app, http.MethodGet, "/api/v1/ai/docs-index/status", readToken, nil, "", nil); st.status != 200 {
		t.Fatalf("status web_read = %d %s", st.status, st.body)
	}
	// ask：web_read 允许（无 chat provider → 400，而不是 403/401）。
	ask := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", readToken, []byte(`{"query":"hi"}`), "application/json", nil)
	if ask.status != http.StatusBadRequest || parseJSONMap(t, ask.body)["error_code"] != "AI_NO_CHAT_PROVIDER" {
		t.Fatalf("ask web_read = %d %s", ask.status, ask.body)
	}
	// parse-tx-image / parse-tx-text：web_read 403；app_write 通过 scope 到请求校验。
	for _, path := range []string{"/api/v1/ai/parse-tx-image", "/api/v1/ai/parse-tx-text"} {
		deny := appRequest(t, env.app, http.MethodPost, path, readToken, []byte(`{}`), "application/json", nil)
		if deny.status != http.StatusForbidden || !strings.Contains(string(deny.body), "Insufficient scope") {
			t.Fatalf("%s web_read = %d %s", path, deny.status, deny.body)
		}
		allow := appRequest(t, env.app, http.MethodPost, path, appToken, []byte(`{}`), "application/json", nil)
		if allow.status != http.StatusUnprocessableEntity {
			t.Fatalf("%s app_write should reach validation: %d %s", path, allow.status, allow.body)
		}
	}
	// test-provider：仅需登录；web_read / app_write 均可，无 scope 也能到 200。
	tpBody, _ := json.Marshal(map[string]any{
		"provider": map[string]any{"apiKey": "", "baseUrl": ""}, "capability": "text",
	})
	for _, tok := range []string{readToken, appToken} {
		tp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", tok, tpBody, "application/json", nil)
		if tp.status != http.StatusOK || parseJSONMap(t, tp.body)["success"] != false {
			t.Fatalf("test-provider scope token = %d %s", tp.status, tp.body)
		}
	}
	// 未认证 401；PAT 403。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/ai/docs-index/status"},
		{http.MethodPost, "/api/v1/ai/ask"},
		{http.MethodPost, "/api/v1/ai/parse-tx-image"},
		{http.MethodPost, "/api/v1/ai/parse-tx-text"},
		{http.MethodPost, "/api/v1/ai/test-provider"},
	} {
		unauth := appRequest(t, env.app, tc.method, tc.path, "", nil, "", nil)
		if unauth.status != http.StatusUnauthorized {
			t.Fatalf("unauth %s = %d %s", tc.path, unauth.status, unauth.body)
		}
		pat := appRequest(t, env.app, tc.method, tc.path, patToken, nil, "", nil)
		if pat.status != http.StatusForbidden || !strings.Contains(string(pat.body), "PAT can only be used for MCP endpoints") {
			t.Fatalf("PAT %s = %d %s", tc.path, pat.status, pat.body)
		}
	}
}

func TestAIAskFlowAndValidation(t *testing.T) {
	fake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/embeddings":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"embedding": []float64{1, 0}}}})
		case "/chat/completions":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if stream, _ := payload["stream"].(bool); stream {
				writeChatStream(w, []string{"你好", "，世界"})
				return
			}
			writeChatContent(w, `{"tx_drafts":[]}`)
		default:
			http.NotFound(w, r)
		}
	})
	env := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "emb-key"})
	token, userID := env.register("ai-ask@example.com", "web")
	env.setAIConfig(userID, aiConfigFor(fake.URL, nil))

	// 校验负例：缺 query / 空 / 超长 / locale 非法 / null / 畸形 JSON。
	badBodies := []struct {
		body string
		loc  string
	}{
		{`{}`, "query"},
		{`{"query":""}`, "query"},
		{`{"query":"` + strings.Repeat("a", 1001) + `"}`, "query"},
		{`{"query":null}`, "query"},
		{`{"query":123}`, "query"},
		{`{"query":"hi","locale":"fr"}`, "locale"},
		{`{"query":"hi","locale":null}`, "locale"},
	}
	for _, tc := range badBodies {
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, []byte(tc.body), "application/json", nil)
		if resp.status != http.StatusUnprocessableEntity {
			t.Fatalf("ask bad body %s = %d %s", tc.body, resp.status, resp.body)
		}
		parsed := parseJSONMap(t, resp.body)
		code, msg := errorEnvelope(t, parsed)
		if code != "VALIDATION_ERROR" || msg != "Request validation failed" || parsed["validation"] == nil {
			t.Fatalf("ask validation envelope = %v", parsed)
		}
	}
	// locale zh-CN / en 合法；query 恰好 1000 字符合法。
	for _, locale := range []string{"zh-CN", "zh-TW", "en"} {
		body := fmt.Sprintf(`{"query":"编辑交易","locale":%q}`, locale)
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, []byte(body), "application/json", nil)
		if resp.status != http.StatusOK {
			t.Fatalf("ask locale=%s = %d %s", locale, resp.status, resp.body)
		}
	}

	fake.reset()
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, []byte(`{"query":"编辑交易","locale":"zh"}`), "application/json", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("ask = %d %s", resp.status, resp.body)
	}
	if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("ask content-type = %q", ct)
	}
	if resp.header.Get("Cache-Control") != "no-store, no-transform" || resp.header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("ask headers = %v", resp.header)
	}
	frames := parseDataSSE(t, resp.body)
	if len(frames) != 4 {
		t.Fatalf("ask frames = %v raw=%s", frames, resp.body)
	}
	if frames[0]["type"] != "chunk" || frames[0]["text"] != "你好" ||
		frames[1]["type"] != "chunk" || frames[1]["text"] != "，世界" ||
		frames[2]["type"] != "sources" || frames[3]["type"] != "done" {
		t.Fatalf("ask frame order = %v", frames)
	}
	if !strings.Contains(string(resp.body), `data: {"type": "chunk", "text": "你好"}`) {
		t.Fatalf("ask chunk wire format = %s", resp.body)
	}
	sources := frames[2]["items"].([]any)
	if len(sources) == 0 {
		t.Fatalf("sources = %v", sources)
	}
	src := sources[0].(map[string]any)
	if src["doc_path"] != "record/edit.md" || src["doc_title"] != "交易记录" ||
		src["section"] != "编辑交易" || src["url"] != "https://example.test/1" {
		t.Fatalf("source item = %v", src)
	}
	// embedding 请求与 chat 请求形状。
	embReqs := fake.requests("/embeddings")
	if len(embReqs) != 1 || embReqs[0].Header.Get("Authorization") != "Bearer emb-key" {
		t.Fatalf("embedding request = %+v", embReqs)
	}
	var embPayload map[string]any
	_ = json.Unmarshal(embReqs[0].Body, &embPayload)
	if embPayload["model"] != "test-model" || embPayload["input"] != "编辑交易" {
		t.Fatalf("embedding payload = %v", embPayload)
	}
	chatReqs := fake.requests("/chat/completions")
	if len(chatReqs) != 1 {
		t.Fatalf("chat requests = %d", len(chatReqs))
	}
	lastChat := chatReqs[len(chatReqs)-1]
	var chatPayload map[string]any
	_ = json.Unmarshal(lastChat.Body, &chatPayload)
	if chatPayload["stream"] != true || chatPayload["model"] != "text-model" || lastChat.Header.Get("Authorization") != "Bearer pk" {
		t.Fatalf("chat payload = %v hdr=%v", chatPayload, lastChat.Header)
	}

	// provider 流中错误：HTTP 200 + error 事件（不再有 sources/done）。
	fake.setHandler(func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/embeddings":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"embedding": []float64{1, 0}}}})
		case "/chat/completions":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	errResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, []byte(`{"query":"编辑交易"}`), "application/json", nil)
	if errResp.status != http.StatusOK {
		t.Fatalf("ask provider error status = %d %s", errResp.status, errResp.body)
	}
	errFrames := parseDataSSE(t, errResp.body)
	if len(errFrames) != 1 || errFrames[0]["type"] != "error" || errFrames[0]["error_code"] != "AI_PROVIDER_ERROR" {
		t.Fatalf("ask provider error frames = %v raw=%s", errFrames, errResp.body)
	}
	if errFrames[0]["message"] != "provider p1 returned HTTP 500" {
		t.Fatalf("ask provider error message = %v", errFrames[0]["message"])
	}

	// 无 chat provider（空 profile）且非空索引 → 400 AI_NO_CHAT_PROVIDER。
	emptyProvToken, emptyProvUser := env.register("ai-ask-noprov@example.com", "web")
	nop := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", emptyProvToken, []byte(`{"query":"x"}`), "application/json", nil)
	if nop.status != http.StatusBadRequest || parseJSONMap(t, nop.body)["error_code"] != "AI_NO_CHAT_PROVIDER" {
		t.Fatalf("ask no provider = %d %s", nop.status, nop.body)
	}
	_ = emptyProvUser

	// 空索引 → 503 AI_DOCS_INDEX_EMPTY（有 provider 时），message 含 Python repr 单引号。
	emptyIndexEnv := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "emb-key", emptyIndex: true})
	eiTok, eiUser := emptyIndexEnv.register("ai-ask-emptyidx@example.com", "web")
	emptyIndexEnv.setAIConfig(eiUser, aiConfigFor(fake.URL, nil))
	eiResp := appRequest(t, emptyIndexEnv.app, http.MethodPost, "/api/v1/ai/ask", eiTok, []byte(`{"query":"x"}`), "application/json", nil)
	if eiResp.status != http.StatusServiceUnavailable {
		t.Fatalf("ask empty index = %d %s", eiResp.status, eiResp.body)
	}
	eiBody := parseJSONMap(t, eiResp.body)
	if eiBody["error_code"] != "AI_DOCS_INDEX_EMPTY" ||
		eiBody["detail"] != "docs index for lang='zh' not loaded; check server data dir" {
		t.Fatalf("ask empty index body = %v", eiBody)
	}
	if code, _ := errorEnvelope(t, eiBody); code != "INTERNAL_ERROR" {
		t.Fatalf("503 error.code = %q", code)
	}

	// 无 EMBEDDING_API_KEY → 503 AI_EMBEDDING_UNAVAILABLE。
	noEmbedEnv := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "__empty__"})
	noTok, noUser := noEmbedEnv.register("ai-ask-noembed@example.com", "web")
	noEmbedEnv.setAIConfig(noUser, aiConfigFor(fake.URL, nil))
	// embeddingKey 传空串需要显式覆盖 mutation。
	noEmbedEnv2 := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "x", mutateAI: func(o *ai.Options) { o.EmbeddingAPIKey = "" }})
	noTok2, noUser2 := noEmbedEnv2.register("ai-ask-noembed2@example.com", "web")
	noEmbedEnv2.setAIConfig(noUser2, aiConfigFor(fake.URL, nil))
	neResp := appRequest(t, noEmbedEnv2.app, http.MethodPost, "/api/v1/ai/ask", noTok2, []byte(`{"query":"x"}`), "application/json", nil)
	if neResp.status != http.StatusServiceUnavailable {
		t.Fatalf("ask no embedding key = %d %s", neResp.status, neResp.body)
	}
	neBody := parseJSONMap(t, neResp.body)
	if neBody["error_code"] != "AI_EMBEDDING_UNAVAILABLE" || neBody["detail"] != ai.EmbeddingUnavailableMessage {
		t.Fatalf("ask no embedding body = %v", neBody)
	}
	_ = noTok
	_ = noUser
}

func TestAIParseTxImageFlow(t *testing.T) {
	var fake *fakeAIServer
	currentContent := `{"tx_drafts":[]}`
	fake = newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		writeChatContent(w, currentContent)
	})
	env := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "emb-key"})
	token, userID := env.register("ai-image@example.com", "web")
	env.createLedger(token, "AI_IMG", "AI Image", "USD")
	// 种子分类/账户：ParentOnly 有子 Lunch（父类不可选），Cash USD 可见，HiddenAcct 隐藏。
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO user_category_projection (user_id, sync_id, name, kind, parent_name) VALUES
		(?, 'cat_p', 'ParentOnly', 'expense', NULL), (?, 'cat_c', 'Lunch', 'expense', 'ParentOnly')`, userID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO user_account_projection (user_id, sync_id, name, currency, initial_balance, hidden) VALUES
		(?, 'acc_1', 'Cash', 'usd', 0, 0), (?, 'acc_2', 'HiddenAcct', 'CNY', 0, 1)`, userID, userID); err != nil {
		t.Fatal(err)
	}
	env.setAIConfig(userID, aiConfigFor(fake.URL, nil))

	// 无 vision provider 时传合法图片 → 400 AI_NO_VISION_PROVIDER（需显式只绑 text）。
	noVisionTok, noVisionUser := env.register("ai-image-novision@example.com", "web")
	env.setAIConfig(noVisionUser, map[string]any{
		"binding":   map[string]any{"textProviderId": "p1"},
		"providers": []any{map[string]any{"id": "p1", "apiKey": "pk", "baseUrl": fake.URL, "textModel": "tm"}},
	})
	imgFields := map[string]string{"ledger_id": "AI_IMG", "locale": "fr"}
	imgBuf, imgType := multipartPayload(t, imgFields, "image", "shot.jpg", "image/jpeg", []byte("fake-jpeg"))
	noVision := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", noVisionTok, imgBuf, imgType, nil)
	if noVision.status != http.StatusBadRequest || parseJSONMap(t, noVision.body)["error_code"] != "AI_NO_VISION_PROVIDER" {
		t.Fatalf("no vision provider = %d %s", noVision.status, noVision.body)
	}

	// 类型非法 / 缺 image / >5MiB。
	wrongType, wtContentType := multipartPayload(t, nil, "image", "note.txt", "text/plain", []byte("hello"))
	wt := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, wrongType, wtContentType, nil)
	if wt.status != http.StatusBadRequest {
		t.Fatalf("wrong image type = %d %s", wt.status, wt.body)
	}
	wtBody := parseJSONMap(t, wt.body)
	if wtBody["error_code"] != "AI_IMAGE_TYPE_INVALID" ||
		wtBody["detail"] != "unsupported image type: 'text/plain'; allowed: ['image/gif', 'image/jpeg', 'image/png', 'image/webp']" {
		t.Fatalf("wrong image type body = %v", wtBody)
	}
	if code, _ := errorEnvelope(t, wtBody); code != "BAD_REQUEST" {
		t.Fatalf("wrong type error.code = %q", code)
	}
	noImageBody, noImageType := multipartPayload(t, map[string]string{"ledger_id": "AI_IMG"}, "", "", "", nil)
	noImage := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, noImageBody, noImageType, nil)
	if noImage.status != http.StatusUnprocessableEntity {
		t.Fatalf("missing image = %d %s", noImage.status, noImage.body)
	}
	exact5MiB := bytes.Repeat([]byte("a"), 5*1024*1024)
	exactBuf, exactType := multipartPayload(t, nil, "image", "big.jpg", "image/jpeg", exact5MiB)
	exact := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, exactBuf, exactType, nil)
	if exact.status != http.StatusBadRequest || parseJSONMap(t, exact.body)["error_code"] != "AI_NO_VISION_PROVIDER" &&
		parseJSONMap(t, exact.body)["error_code"] != "AI_IMAGE_TYPE_INVALID" {
		// 5MiB 通过大小检查（profile 有 vision provider → 继续解析）；若解析成功 200 也可接受。
		if exact.status != http.StatusOK {
			t.Fatalf("exactly 5MiB = %d %s", exact.status, exact.body)
		}
	}
	tooBigBuf, tooBigType := multipartPayload(t, nil, "image", "big.jpg", "image/jpeg", append(exact5MiB, 'b'))
	tooBig := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, tooBigBuf, tooBigType, nil)
	if tooBig.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("5MiB+1 = %d %s", tooBig.status, tooBig.body)
	}
	tbBody := parseJSONMap(t, tooBig.body)
	if tbBody["error_code"] != "AI_IMAGE_TOO_LARGE" || tbBody["detail"] != "image size 5242881 exceeds 5MB" {
		t.Fatalf("too big body = %v", tbBody)
	}
	if code, _ := errorEnvelope(t, tbBody); code != "INTERNAL_ERROR" {
		t.Fatalf("413 error.code = %q", code)
	}

	// happy path：规范化草稿 + image_id 缓存 + 跨域批量写复用同一 ImageCache。
	currentContent = `{"tx_drafts":[
		{"type":"expense","amount":12.5,"currency":"$","happened_at":"2026-01-02","category_name":" 餐饮 ","account_name":"现金","from_account_name":"","to_account_name":"","note":" 午饭 ","tags":["b"," ","a"],"confidence":"high"},
		{"type":"unknown","amount":-3,"currency":"usd","happened_at":null,"category_name":null,"account_name":null,"note":null,"tags":null,"confidence":"x"},
		{"type":"income","amount":"bad","happened_at":"x"},
		{"amount":true,"type":"transfer"}
	]}`
	fake.reset()
	imageBytes := []byte("shared-image-bytes")
	happyBuf, happyType := multipartPayload(t, map[string]string{"ledger_id": "AI_IMG", "locale": "fr"}, "image", "shot.jpg", "image/jpeg", imageBytes)
	happy := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, happyBuf, happyType, nil)
	if happy.status != http.StatusOK {
		t.Fatalf("parse-tx-image happy = %d %s", happy.status, happy.body)
	}
	happyBody := parseJSONMap(t, happy.body)
	if len(happyBody) != 2 {
		t.Fatalf("parse-tx-image keys = %v", happyBody)
	}
	drafts := happyBody["tx_drafts"].([]any)
	if len(drafts) != 3 {
		t.Fatalf("drafts len = %d %v", len(drafts), drafts)
	}
	d0 := drafts[0].(map[string]any)
	if d0["type"] != "expense" || d0["amount"].(float64) != 12.5 || d0["currency"] != "USD" ||
		d0["happened_at"] != "2026-01-02" || d0["category_name"] != "餐饮" || d0["account_name"] != "现金" ||
		d0["from_account_name"] != nil || d0["to_account_name"] != nil || d0["note"] != "午饭" ||
		d0["confidence"] != "high" {
		t.Fatalf("draft0 = %v", d0)
	}
	if tags, _ := d0["tags"].([]any); len(tags) != 2 || tags[0] != "b" || tags[1] != "a" {
		t.Fatalf("draft0 tags = %v", d0["tags"])
	}
	d1 := drafts[1].(map[string]any)
	if d1["type"] != "expense" || d1["amount"].(float64) != 3 || d1["currency"] != "USD" ||
		d1["happened_at"] != "" || d1["category_name"] != "" || d1["account_name"] != "" || d1["note"] != "" ||
		d1["from_account_name"] != nil || d1["to_account_name"] != nil || d1["confidence"] != "medium" {
		t.Fatalf("draft1 = %v", d1)
	}
	if tags, _ := d1["tags"].([]any); len(tags) != 0 {
		t.Fatalf("draft1 tags = %v", d1["tags"])
	}
	d2 := drafts[2].(map[string]any)
	if d2["type"] != "transfer" || d2["amount"].(float64) != 1 {
		t.Fatalf("draft2 (bool amount) = %v", d2)
	}
	imageID := happyBody["image_id"].(string)
	if len(imageID) != 32 {
		t.Fatalf("image_id = %q", imageID)
	}
	if data, mime, ok := env.write.ImageCache().PeekImage(userID, imageID); !ok || mime != "image/jpeg" || !bytes.Equal(data, imageBytes) {
		t.Fatalf("shared ImageCache miss: ok=%v mime=%q data=%q", ok, mime, data)
	}
	// 捕获的 prompt 含 ledger 上下文且排除父分类/隐藏账户，图片 data URL 正确。
	chatReqs := fake.requests("/chat/completions")
	if len(chatReqs) == 0 {
		t.Fatal("no chat request captured")
	}
	promptBody := string(chatReqs[len(chatReqs)-1].Body)
	if !strings.Contains(promptBody, "Lunch") || !strings.Contains(promptBody, "Cash") ||
		strings.Contains(promptBody, "ParentOnly") || strings.Contains(promptBody, "HiddenAcct") {
		t.Fatalf("prompt ledger context wrong: %s", promptBody)
	}
	if !strings.Contains(promptBody, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(imageBytes)) {
		t.Fatalf("prompt missing image data url")
	}

	// 跨域：同一 ImageCache 的 image_id 可被写路径 batch 消费并落盘为附件。
	batchStatus, batchBody, batchRaw := authRequest(t, env.app, http.MethodPost, "/api/v1/write/ledgers/AI_IMG/transactions/batch", map[string]any{
		"base_change_id":  0,
		"transactions":    []any{map[string]any{"tx_type": "expense", "amount": 12.5, "happened_at": "2026-01-02T00:00:00Z"}},
		"attach_image_id": imageID,
	}, bearer(token))
	if batchStatus != http.StatusOK {
		t.Fatalf("batch with ai image_id = %d %s", batchStatus, batchRaw)
	}
	if att, _ := batchBody["attachment_id"].(string); att == "" {
		t.Fatalf("batch attachment_id missing: %s", batchRaw)
	}
	if _, _, ok := env.write.ImageCache().PeekImage(userID, imageID); ok {
		t.Fatal("image should be consumed by batch")
	}
	// 附件校验失败/未缓存 miss 不产生附件。
	missStatus, missBody, missRaw := authRequest(t, env.app, http.MethodPost, "/api/v1/write/ledgers/AI_IMG/transactions/batch", map[string]any{
		"base_change_id":  0,
		"transactions":    []any{map[string]any{"tx_type": "expense", "amount": 1.0, "happened_at": "2026-01-02T00:00:00Z"}},
		"attach_image_id": "deadbeefdeadbeefdeadbeefdeadbeef",
	}, bearer(token))
	if missStatus != http.StatusOK || missBody["attachment_id"] != nil {
		t.Fatalf("batch image miss = %d %s", missStatus, missRaw)
	}

	// 422 AI_SCHEMA_INVALID（raw 为 JSON 文本）。
	currentContent = `{"items":[]}`
	schemaBuf, schemaType := multipartPayload(t, nil, "image", "shot.jpg", "image/jpeg", []byte("schema-bytes"))
	schemaResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, schemaBuf, schemaType, nil)
	if schemaResp.status != http.StatusUnprocessableEntity {
		t.Fatalf("schema invalid = %d %s", schemaResp.status, schemaResp.body)
	}
	schemaBody := parseJSONMap(t, schemaResp.body)
	if schemaBody["error_code"] != "AI_SCHEMA_INVALID" || schemaBody["raw"] != `{"items": []}` ||
		!strings.Contains(schemaBody["detail"].(string), "`tx_drafts` missing or not array") {
		t.Fatalf("schema invalid body = %v", schemaBody)
	}
	// 422 AI_PARSE_FAILED（两次尝试都非 JSON；raw 为原始 content ≤1000）。
	longBad := strings.Repeat("x", 1200)
	currentContent = longBad
	parseBuf, parseType := multipartPayload(t, nil, "image", "shot.jpg", "image/png", []byte("parse-bytes"))
	parseResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, parseBuf, parseType, nil)
	if parseResp.status != http.StatusUnprocessableEntity {
		t.Fatalf("parse failed = %d %s", parseResp.status, parseResp.body)
	}
	parseBody := parseJSONMap(t, parseResp.body)
	if parseBody["error_code"] != "AI_PARSE_FAILED" || len([]rune(parseBody["detail"].(string))) > 200 ||
		parseBody["raw"] != strings.Repeat("x", 1000) {
		t.Fatalf("parse failed body rawlen=%d detail=%v", len(parseBody["raw"].(string)), parseBody["detail"])
	}
	// 期望 502 与 AI_PROVIDER_ERROR。
	fake.setHandler(func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "provider down", http.StatusInternalServerError)
	})
	provBuf, provType := multipartPayload(t, nil, "image", "shot.jpg", "image/gif", []byte("provider-bytes"))
	provResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", token, provBuf, provType, nil)
	if provResp.status != http.StatusBadGateway {
		t.Fatalf("provider error = %d %s", provResp.status, provResp.body)
	}
	provBody := parseJSONMap(t, provResp.body)
	if provBody["error_code"] != "AI_PROVIDER_ERROR" || provBody["detail"] != "provider p1 returned HTTP 500" {
		t.Fatalf("provider error body = %v", provBody)
	}
	if code, _ := errorEnvelope(t, provBody); code != "INTERNAL_ERROR" {
		t.Fatalf("502 error.code = %q", code)
	}
}

func TestAIParseTxTextFlowAndRetry(t *testing.T) {
	var fake *fakeAIServer
	var calls int
	var mu sync.Mutex
	fake = newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			writeChatContent(w, "not json at all")
			return
		}
		writeChatContent(w, `{"tx_drafts":[{"type":"income","amount":88,"currency":"CNY","happened_at":"2026-01-05","category_name":"工资","account_name":"银行卡","note":"工资","tags":["工资"],"confidence":"high"}]}`)
	})
	env := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "emb-key", mutateAI: func(o *ai.Options) {
		o.JSONTimeout = 2 * time.Second
	}})
	token, userID := env.register("ai-text@example.com", "web")

	// 无 chat provider → 400（先于 ledger context）。
	noProv := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-text", token, []byte(`{"text":"午饭 30 元"}`), "application/json", nil)
	if noProv.status != http.StatusBadRequest || parseJSONMap(t, noProv.body)["error_code"] != "AI_NO_CHAT_PROVIDER" {
		t.Fatalf("text no provider = %d %s", noProv.status, noProv.body)
	}
	env.setAIConfig(userID, aiConfigFor(fake.URL, map[string]any{"parseTxTextPrompt": "FOLLOW THIS CUSTOM RULE."}))

	// 校验：缺 text / 空 / 超 5000 / null / 非字符串 / ledger_id 非字符串 / locale 非法。
	badBodies := []string{
		`{}`,
		`{"text":""}`,
		`{"text":"` + strings.Repeat("字", 5001) + `"}`,
		`{"text":null}`,
		`{"text":123}`,
		`{"text":"x","ledger_id":123}`,
		`{"text":"x","locale":"de"}`,
		`{"text":"x","locale":null}`,
	}
	for _, body := range badBodies {
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-text", token, []byte(body), "application/json", nil)
		if resp.status != http.StatusUnprocessableEntity {
			t.Fatalf("parse-tx-text bad %s = %d %s", body, resp.status, resp.body)
		}
		parsed := parseJSONMap(t, resp.body)
		if code, _ := errorEnvelope(t, parsed); code != "VALIDATION_ERROR" || parsed["validation"] == nil {
			t.Fatalf("parse-tx-text validation envelope = %v", parsed)
		}
	}
	// ledger_id:null 合法；首次非 JSON → attempt1（temperature 0.05 无 response_format）成功。
	mu.Lock()
	calls = 0
	mu.Unlock()
	fake.reset()
	okBody := fmt.Sprintf(`{"text":%q,"ledger_id":null,"locale":"zh-CN"}`, strings.Repeat("字", 5000))
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-text", token, []byte(okBody), "application/json", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("parse-tx-text retry success = %d %s", resp.status, resp.body)
	}
	body := parseJSONMap(t, resp.body)
	if len(body) != 1 {
		t.Fatalf("parse-tx-text response keys = %v", body)
	}
	drafts := body["tx_drafts"].([]any)
	if len(drafts) != 1 {
		t.Fatalf("parse-tx-text drafts = %v", drafts)
	}
	d := drafts[0].(map[string]any)
	if d["type"] != "income" || d["amount"].(float64) != 88 || d["currency"] != "CNY" ||
		d["category_name"] != "工资" || d["account_name"] != "银行卡" || d["confidence"] != "high" {
		t.Fatalf("parse-tx-text draft = %v", d)
	}
	reqs := fake.requests("/chat/completions")
	if len(reqs) != 2 {
		t.Fatalf("parse-tx-text retry request count = %d", len(reqs))
	}
	var p0, p1 map[string]any
	_ = json.Unmarshal(reqs[0].Body, &p0)
	_ = json.Unmarshal(reqs[1].Body, &p1)
	if p0["temperature"].(float64) != 0.2 || p0["response_format"] == nil {
		t.Fatalf("attempt0 payload = %v", p0)
	}
	if p1["temperature"].(float64) != 0.05 {
		t.Fatalf("attempt1 temperature = %v", p1["temperature"])
	}
	if _, ok := p1["response_format"]; ok {
		t.Fatalf("attempt1 should omit response_format: %v", p1)
	}
	if !strings.Contains(string(reqs[0].Body), "FOLLOW THIS CUSTOM RULE.") {
		t.Fatalf("custom prompt / text not in payload: %s", reqs[0].Body)
	}

	// 502 AI_PROVIDER_ERROR（HTTP 401 非重试）。
	fake.setHandler(func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	fake.reset()
	prov := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-text", token, []byte(`{"text":"x"}`), "application/json", nil)
	if prov.status != http.StatusBadGateway || parseJSONMap(t, prov.body)["error_code"] != "AI_PROVIDER_ERROR" {
		t.Fatalf("parse-tx-text provider error = %d %s", prov.status, prov.body)
	}
	if len(fake.requests("/chat/completions")) != 1 {
		t.Fatalf("non-JSON-parse 502 should not retry, requests=%d", len(fake.requests("/chat/completions")))
	}

	// 超时：两次尝试都超时 → 502 AI_PROVIDER_ERROR（message 含 timed out）。
	slowFake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		time.Sleep(150 * time.Millisecond)
		writeChatContent(w, `{"tx_drafts":[]}`)
	})
	slowEnv := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.JSONTimeout = 40 * time.Millisecond
	}})
	slowTok, slowUser := slowEnv.register("ai-text-slow@example.com", "web")
	slowEnv.setAIConfig(slowUser, aiConfigFor(slowFake.URL, nil))
	slow := appRequest(t, slowEnv.app, http.MethodPost, "/api/v1/ai/parse-tx-text", slowTok, []byte(`{"text":"x"}`), "application/json", nil)
	if slow.status != http.StatusBadGateway {
		t.Fatalf("timeout parse = %d %s", slow.status, slow.body)
	}
	slowBody := parseJSONMap(t, slow.body)
	if slowBody["error_code"] != "AI_PROVIDER_ERROR" || !strings.Contains(slowBody["detail"].(string), "timed out after") {
		t.Fatalf("timeout body = %v", slowBody)
	}
}

func TestAITestProviderFlowAndRateLimit(t *testing.T) {
	var fake *fakeAIServer
	rejectTemp := true
	fake = newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/chat/completions":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			model, _ := payload["model"].(string)
			if model == "text-model" && rejectTemp {
				if _, has := payload["temperature"]; has {
					writeJSON(w, http.StatusBadRequest, map[string]any{
						"error": map[string]any{"message": "temperature is not supported for this model", "param": "temperature"},
					})
					return
				}
				writeChatContent(w, "  hello text  ")
				return
			}
			if model == "vision-model" {
				msgs, _ := payload["messages"].([]any)
				if len(msgs) == 1 {
					m := msgs[0].(map[string]any)
					content, _ := m["content"].([]any)
					if len(content) == 2 {
						writeChatContent(w, strings.Repeat("v", 260))
						return
					}
				}
				http.Error(w, "bad vision payload", http.StatusBadRequest)
				return
			}
			http.Error(w, "unexpected model "+model, http.StatusBadRequest)
		case "/audio/transcriptions":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "no file", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()
			if header.Filename != "silence.wav" || len(data) != len(ai.TEST_WAV_BYTES) || !bytes.Equal(data, ai.TEST_WAV_BYTES) ||
				r.FormValue("model") != "audio-model" {
				http.Error(w, "bad speech sample", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"text": "  hello speech  "})
		default:
			http.NotFound(w, r)
		}
	})
	env := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.TestTextTimeout = 300 * time.Millisecond
	}})
	token, userID := env.register("ai-test-provider@example.com", "web")
	_ = userID

	baseProvider := func() map[string]any {
		return map[string]any{
			"id": "p1", "name": "P", "isBuiltIn": false, "apiKey": "pk", "baseUrl": fake.URL + "/",
			"textModel": "text-model", "visionModel": "vision-model", "audioModel": "audio-model",
		}
	}
	// 校验：provider 缺失 / 非对象 / capability 缺失 / 非法 / 字段类型错误 / null。
	badBodies := []struct {
		body string
		loc  string
	}{
		{`{}`, "provider"},
		{`{"provider":null,"capability":"text"}`, "provider"},
		{`{"provider":[],"capability":"text"}`, "provider"},
		{`{"provider":{},"capability":"bogus"}`, "capability"},
		{`{"provider":{}}`, "capability"},
		{`{"provider":{"apiKey":null},"capability":"text"}`, "apiKey"},
		{`{"provider":{"baseUrl":1},"capability":"text"}`, "baseUrl"},
		{`{"provider":{"isBuiltIn":null},"capability":"text"}`, "isBuiltIn"},
		{`{"provider":{"id":1},"capability":"text"}`, "id"},
	}
	for _, tc := range badBodies {
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, []byte(tc.body), "application/json", nil)
		if resp.status != http.StatusUnprocessableEntity {
			t.Fatalf("test-provider bad %s = %d %s", tc.body, resp.status, resp.body)
		}
		parsed := parseJSONMap(t, resp.body)
		if code, _ := errorEnvelope(t, parsed); code != "VALIDATION_ERROR" {
			t.Fatalf("test-provider validation = %v", parsed)
		}
	}
	// 缺字段：apiKey/baseUrl 空 → 200 success=false AI_TEST_MISSING_FIELDS。
	missing := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token,
		[]byte(`{"provider":{"apiKey":"  ","baseUrl":""},"capability":"text"}`), "application/json", nil)
	if missing.status != http.StatusOK {
		t.Fatalf("missing fields = %d %s", missing.status, missing.body)
	}
	mBody := parseJSONMap(t, missing.body)
	if mBody["success"] != false || mBody["error_code"] != "AI_TEST_MISSING_FIELDS" ||
		mBody["error_message"] != "apiKey or baseUrl empty" || mBody["latency_ms"].(float64) != 0 || mBody["preview"] != "" {
		t.Fatalf("missing fields body = %v", mBody)
	}
	// 缺 model → 200 success=false message "<cap> model not configured"。
	noModelProvider := baseProvider()
	noModelProvider["textModel"] = ""
	noModelBody, _ := json.Marshal(map[string]any{"provider": noModelProvider, "capability": "text"})
	noModel := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, noModelBody, "application/json", nil)
	nmBody := parseJSONMap(t, noModel.body)
	if noModel.status != 200 || nmBody["error_code"] != "AI_TEST_MISSING_FIELDS" || nmBody["error_message"] != "text model not configured" {
		t.Fatalf("missing model body = %v", nmBody)
	}

	// text 成功：temperature 被拒 → adaptive 摘除参数重发。
	fake.reset()
	textBody, _ := json.Marshal(map[string]any{"provider": baseProvider(), "capability": "text"})
	textResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, textBody, "application/json", nil)
	if textResp.status != http.StatusOK {
		t.Fatalf("test text = %d %s", textResp.status, textResp.body)
	}
	tBody := parseJSONMap(t, textResp.body)
	if tBody["success"] != true || tBody["preview"] != "hello text" || tBody["error_code"] != nil || tBody["error_message"] != nil {
		t.Fatalf("text response = %v", tBody)
	}
	textReqs := fake.requests("/chat/completions")
	if len(textReqs) != 2 {
		t.Fatalf("adaptive retry per attempt expected 2 requests, got %d", len(textReqs))
	}
	var tp0, tp1 map[string]any
	_ = json.Unmarshal(textReqs[0].Body, &tp0)
	_ = json.Unmarshal(textReqs[1].Body, &tp1)
	if tp0["max_tokens"].(float64) != 16 || tp0["temperature"].(float64) != 0.2 || tp0["model"] != "text-model" {
		t.Fatalf("test text attempt0 = %v", tp0)
	}
	if _, ok := tp1["temperature"]; ok {
		t.Fatalf("adaptive retry kept temperature: %v", tp1)
	}
	msgs := tp0["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || msgs[0].(map[string]any)["content"] != "hi" {
		t.Fatalf("test text messages = %v", tp0["messages"])
	}
	// vision 成功：preview 截断 200，请求带 64x64 JPEG data URL。
	fake.reset()
	visionBody, _ := json.Marshal(map[string]any{"provider": baseProvider(), "capability": "vision"})
	visionResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, visionBody, "application/json", nil)
	if visionResp.status != http.StatusOK {
		t.Fatalf("test vision = %d %s", visionResp.status, visionResp.body)
	}
	vBody := parseJSONMap(t, visionResp.body)
	if vBody["success"] != true || len(vBody["preview"].(string)) != 200 || !strings.HasPrefix(vBody["preview"].(string), "vvvv") {
		t.Fatalf("vision response = %v", vBody)
	}
	visionReqs := fake.requests("/chat/completions")
	if len(visionReqs) == 0 || !strings.Contains(string(visionReqs[len(visionReqs)-1].Body), ai.TEST_JPEG_DATA_URL) ||
		!strings.Contains(string(visionReqs[len(visionReqs)-1].Body), `"describe"`) {
		t.Fatalf("vision request missing sample/payload: %s", visionReqs[len(visionReqs)-1].Body)
	}
	// speech 成功：multipart 字段 file=silence.wav(16044B 静音 WAV) + model，preview strip。
	fake.reset()
	speechBody, _ := json.Marshal(map[string]any{"provider": baseProvider(), "capability": "speech"})
	speechResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, speechBody, "application/json", nil)
	if speechResp.status != http.StatusOK {
		t.Fatalf("test speech = %d %s", speechResp.status, speechResp.body)
	}
	sBody := parseJSONMap(t, speechResp.body)
	if sBody["success"] != true || sBody["preview"] != "hello speech" {
		t.Fatalf("speech response = %v", sBody)
	}
	speechReqs := fake.requests("/audio/transcriptions")
	if len(speechReqs) != 1 || !strings.HasPrefix(speechReqs[0].ContentType, "multipart/form-data") ||
		speechReqs[0].Header.Get("Authorization") != "Bearer pk" {
		t.Fatalf("speech request = %+v", speechReqs)
	}

	// 错误分类：401 → AI_TEST_AUTH；404 → AI_TEST_MODEL_NOT_FOUND；均 200 success=false。
	fake.setHandler(func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	})
	errBody, _ := json.Marshal(map[string]any{"provider": baseProvider(), "capability": "text"})
	errResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, errBody, "application/json", nil)
	if errResp.status != http.StatusOK {
		t.Fatalf("provider 401 status = %d %s", errResp.status, errResp.body)
	}
	eBody := parseJSONMap(t, errResp.body)
	if eBody["success"] != false || eBody["error_code"] != "AI_TEST_AUTH" ||
		eBody["error_message"] != "401: bad key\n" {
		t.Fatalf("provider 401 body = %v", eBody)
	}
	fake.setHandler(func(w http.ResponseWriter, r *http.Request, body []byte) {
		http.Error(w, "model missing", http.StatusNotFound)
	})
	nfResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, errBody, "application/json", nil)
	nfBody := parseJSONMap(t, nfResp.body)
	if nfBody["success"] != false || nfBody["error_code"] != "AI_TEST_MODEL_NOT_FOUND" {
		t.Fatalf("provider 404 body = %v", nfBody)
	}

	// 超时：挂起的 fake + 短 timeout → 200 success=false AI_TEST_TIMEOUT。
	slowFake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		time.Sleep(150 * time.Millisecond)
		writeChatContent(w, "late")
	})
	slowEnv := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.TestTextTimeout = 30 * time.Millisecond
	}})
	slowTok, _ := slowEnv.register("ai-test-slow@example.com", "web")
	slowProvider := baseProvider()
	slowProvider["baseUrl"] = slowFake.URL
	slowBody, _ := json.Marshal(map[string]any{"provider": slowProvider, "capability": "text"})
	slowResp := appRequest(t, slowEnv.app, http.MethodPost, "/api/v1/ai/test-provider", slowTok, slowBody, "application/json", nil)
	if slowResp.status != http.StatusOK {
		t.Fatalf("slow status = %d %s", slowResp.status, slowResp.body)
	}
	slowRes := parseJSONMap(t, slowResp.body)
	if slowRes["success"] != false || slowRes["error_code"] != "AI_TEST_TIMEOUT" {
		t.Fatalf("slow body = %v", slowRes)
	}

	// 限流：schema 校验失败不占额度；valid 请求按 user 30 次/60s（注入小额度）。
	limEnv := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.RateLimiter = ai.NewRateLimiter(60*time.Second, 1, o.Clock)
	}})
	limTok, limUser := limEnv.register("ai-test-limit@example.com", "web")
	limEnv.setAIConfig(limUser, aiConfigFor(fake.URL, nil))
	limFake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeChatContent(w, "ok")
	})
	limProvider := baseProvider()
	limProvider["baseUrl"] = limFake.URL
	limValid, _ := json.Marshal(map[string]any{"provider": limProvider, "capability": "text"})
	// schema 失败 422 不计数。
	badLim := appRequest(t, limEnv.app, http.MethodPost, "/api/v1/ai/test-provider", limTok, []byte(`{}`), "application/json", nil)
	if badLim.status != http.StatusUnprocessableEntity {
		t.Fatalf("limit invalid schema = %d", badLim.status)
	}
	first := appRequest(t, limEnv.app, http.MethodPost, "/api/v1/ai/test-provider", limTok, limValid, "application/json", nil)
	if first.status != http.StatusOK {
		t.Fatalf("limit first = %d %s", first.status, first.body)
	}
	second := appRequest(t, limEnv.app, http.MethodPost, "/api/v1/ai/test-provider", limTok, limValid, "application/json", nil)
	if second.status != http.StatusTooManyRequests {
		t.Fatalf("limit second = %d %s", second.status, second.body)
	}
	limBody := parseJSONMap(t, second.body)
	if limBody["error_code"] != "AI_TEST_RATE_LIMITED" {
		t.Fatalf("limit envelope = %v", limBody)
	}
	if code, _ := errorEnvelope(t, limBody); code != "RATE_LIMITED" {
		t.Fatalf("429 error.code = %q", code)
	}
	limEnv.now = limEnv.now.Add(61 * time.Second)
	third := appRequest(t, limEnv.app, http.MethodPost, "/api/v1/ai/test-provider", limTok, limValid, "application/json", nil)
	if third.status != http.StatusOK {
		t.Fatalf("limit after window = %d %s", third.status, third.body)
	}
}

func TestAIAskHoldsCallLeaseUntilStreamCompletes(t *testing.T) {
	started := make(chan struct{})
	releaseStream := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStream) }) }
	t.Cleanup(release)

	fake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/embeddings":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"embedding": []float64{1, 0}}}})
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			raw, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": "首段"}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			if flusher != nil {
				flusher.Flush()
			}
			startOnce.Do(func() { close(started) })
			<-releaseStream
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	})
	env := newAITestEnv(t, aiTestEnvOptions{
		embeddingBaseURL: fake.URL,
		embeddingKey:     "emb-key",
		mutateAI: func(o *ai.Options) {
			o.CallLimiter = ai.NewCallLimiter(time.Minute, 100, 1, 1, o.Clock)
		},
	})
	token, userID := env.register("ai-ask-lease@example.com", "web")
	env.setAIConfig(userID, aiConfigFor(fake.URL, nil))

	done := make(chan error, 1)
	go func() {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/ai/ask",
			strings.NewReader(`{"query":"编辑交易","locale":"zh"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first ask stream did not start")
	}

	// 第一条流的回调已经开始但尚未结束；handler 早已返回，并发名额仍应被持有。
	time.Sleep(100 * time.Millisecond)
	second := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token,
		[]byte(`{"query":"编辑交易","locale":"zh"}`), "application/json", nil)
	if second.status != http.StatusTooManyRequests {
		release()
		t.Fatalf("concurrent ask while stream active = %d %s", second.status, second.body)
	}

	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first ask failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first ask did not finish after releasing stream")
	}
	third := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token,
		[]byte(`{"query":"编辑交易","locale":"zh"}`), "application/json", nil)
	if third.status != http.StatusOK {
		t.Fatalf("ask after stream completion = %d %s", third.status, third.body)
	}
}
