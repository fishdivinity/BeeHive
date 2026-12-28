package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "ai.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return st
}

func mustExec(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := st.DB().Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func TestLoadLedgerContext(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	for _, uid := range []string{"u1", "u2", "u3"} {
		mustExec(t, st, `INSERT INTO users (id, email, password_hash, created_at) VALUES (?, ?, 'x', '2026-01-01 00:00:00.000000')`, uid, uid+"@test.com")
	}
	mustExec(t, st, `INSERT INTO ledgers (id, user_id, external_id, name, currency, month_start_day, created_at) VALUES
		('l1','u1','led1','L1','USD',1,'2026-01-01 00:00:00.000000'),
		('l2','u2','led2','L2','EUR',1,'2026-01-01 00:00:00.000000'),
		('l3','u1','shared1','L3','HKD',1,'2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO ledger_members (ledger_id, user_id, role, joined_at) VALUES
		('l1','u1','owner','2026-01-01 00:00:00.000000'),
		('l2','u2','owner','2026-01-01 00:00:00.000000'),
		('l3','u1','owner','2026-01-01 00:00:00.000000'),
		('l3','u2','viewer','2026-01-01 00:00:00.000000')`)
	// u1 分类：Food 有子分类应排除；Lunch/Coffee 子分类可选；Transport/Salary 无可选子分类。
	mustExec(t, st, `INSERT INTO user_category_projection (user_id, sync_id, name, kind, parent_name) VALUES
		('u1','c1','Food','expense',NULL),
		('u1','c2','Lunch','expense','Food'),
		('u1','c3','Coffee','expense','Food'),
		('u1','c4','Transport','expense',NULL),
		('u1','c5','Salary','income',NULL),
		('u1','c6','','expense','Food'),
		('u2','c7','Other','expense',NULL)`)
	mustExec(t, st, `INSERT INTO user_account_projection (user_id, sync_id, name, currency, hidden) VALUES
		('u1','a1','Cash','cny',0),
		('u1','a2','Chase','usd',0),
		('u1','a3','Hidden','CNY',1),
		('u1','a4','NoCur','',0),
		('u1','a5','Cash','USD',0),
		('u2','a6','OtherAcct','EUR',0)`)
	svc := New(Options{Store: st, Clock: func() time.Time { return time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC) }})

	// 传 ledger_id：用账本 owner 的上下文；viewer 也能解析（上游无 roles 过滤）。
	for _, tc := range []struct {
		name     string
		user     string
		ledgerID string
		currency string
		cats     []string
		acctName []string
	}{
		{"owner ledger", "u1", "led1", "USD", []string{"Coffee", "Lunch", "Salary", "Transport"}, []string{"Cash", "Cash", "Chase", "NoCur"}},
		{"shared viewer", "u2", "shared1", "HKD", []string{"Coffee", "Lunch", "Salary", "Transport"}, []string{"Cash", "Cash", "Chase", "NoCur"}},
		{"own ledger", "u2", "led2", "EUR", []string{"Other"}, []string{"OtherAcct"}},
	} {
		lid := tc.ledgerID
		got, err := svc.LoadLedgerContext(ctx, &lid, tc.user)
		if err != nil {
			t.Fatal(err)
		}
		if got.LedgerCurrency != tc.currency || strings.Join(got.Categories, ",") != strings.Join(tc.cats, ",") {
			t.Fatalf("%s: context=%+v", tc.name, got)
		}
		var names []string
		for _, a := range got.Accounts {
			names = append(names, a.Name)
		}
		if strings.Join(names, ",") != strings.Join(tc.acctName, ",") {
			t.Fatalf("%s: accounts=%+v", tc.name, got.Accounts)
		}
	}
	// 不可见 ledger_id → 空上下文 + CNY。
	bad := "nope"
	got, err := svc.LoadLedgerContext(ctx, &bad, "u1")
	if err != nil || got.LedgerCurrency != "CNY" || len(got.Categories) != 0 || len(got.Accounts) != 0 {
		t.Fatalf("bad ledger context = %+v err=%v", got, err)
	}
	// 不传 ledger_id：u1 有两个自有账本 → CNY；u2 只有一个自有账本 → 其币种 EUR。
	got, _ = svc.LoadLedgerContext(ctx, nil, "u1")
	if got.LedgerCurrency != "CNY" {
		t.Fatalf("u1 multi-ledger currency = %q", got.LedgerCurrency)
	}
	got, _ = svc.LoadLedgerContext(ctx, nil, "u2")
	if got.LedgerCurrency != "EUR" || len(got.Categories) != 1 || got.Categories[0] != "Other" {
		t.Fatalf("u2 single ledger context = %+v", got)
	}
	empty := ""
	got, _ = svc.LoadLedgerContext(ctx, &empty, "u2")
	if got.LedgerCurrency != "EUR" || len(got.Categories) != 1 {
		t.Fatalf("empty ledger_id should behave as nil: %+v", got)
	}
	// 没有账本的用户 → CNY + 空。
	got, _ = svc.LoadLedgerContext(ctx, nil, "u3")
	if got.LedgerCurrency != "CNY" || len(got.Categories) != 0 || len(got.Accounts) != 0 {
		t.Fatalf("u3 context = %+v", got)
	}
}

func TestSamplesMatchUpstreamBytes(t *testing.T) {
	jpegSum := sha256.Sum256(TEST_JPEG_BYTES)
	if len(TEST_JPEG_BYTES) != 694 || hex.EncodeToString(jpegSum[:]) != "50e788e73dbdbbac4e5f8b656166232e7e5935a4ee2102bbd73325f4ea1d2168" {
		t.Fatalf("jpeg bytes = len %d sha %x", len(TEST_JPEG_BYTES), jpegSum)
	}
	if TEST_JPEG_DATA_URL != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(TEST_JPEG_BYTES) {
		t.Fatal("jpeg data URL mismatch")
	}
	wavSum := sha256.Sum256(TEST_WAV_BYTES)
	if len(TEST_WAV_BYTES) != 16044 || hex.EncodeToString(wavSum[:]) != "56d4af65701c26df20bd4021eda95b6e830348ce3a746086079fe89285548dc9" {
		t.Fatalf("wav bytes = len %d sha %x", len(TEST_WAV_BYTES), wavSum)
	}
	if string(TEST_WAV_BYTES[:4]) != "RIFF" || string(TEST_WAV_BYTES[8:16]) != "WAVEfmt " ||
		string(TEST_WAV_BYTES[36:40]) != "data" || binary.LittleEndian.Uint32(TEST_WAV_BYTES[40:44]) != 16000 {
		t.Fatalf("wav header malformed: %x", TEST_WAV_BYTES[:44])
	}
}

func TestClassifyTestProviderError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{401, "", "AI_TEST_AUTH"},
		{403, "", "AI_TEST_AUTH"},
		{429, "", "AI_TEST_RATE_LIMITED"},
		{404, "anything", "AI_TEST_MODEL_NOT_FOUND"},
		{400, "invalid temperature: only 1 is allowed for this model", "AI_TEST_UNKNOWN"},
		{400, "model not found", "AI_TEST_MODEL_NOT_FOUND"},
		{422, "model is not supported", "AI_TEST_MODEL_NOT_FOUND"},
		{400, "Model Invalid", "AI_TEST_MODEL_NOT_FOUND"},
		{400, "bad request", "AI_TEST_UNKNOWN"},
		{422, "model temperature", "AI_TEST_UNKNOWN"},
		{500, "model not found", "AI_TEST_UNKNOWN"},
		{200, "", "AI_TEST_UNKNOWN"},
	}
	for _, tc := range cases {
		if got := ClassifyTestProviderError(tc.status, tc.body); got != tc.want {
			t.Fatalf("classify(%d,%q)=%s want %s", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestDecodeTestProviderRequest(t *testing.T) {
	req, err := DecodeTestProviderRequest([]byte(`{"provider":{"id":"p1","name":"N","isBuiltIn":true,"apiKey":"sk","baseUrl":"https://x/v1","textModel":"tm","visionModel":"vm","audioModel":"am","extra":"ignored"},"capability":"vision","ignored":1}`))
	if err != nil {
		t.Fatal(err)
	}
	p := req.Provider
	if p.ID == nil || *p.ID != "p1" || p.Name == nil || *p.Name != "N" || !p.IsBuiltIn || p.APIKey != "sk" ||
		p.BaseURL != "https://x/v1" || p.TextModel != "tm" || p.VisionModel != "vm" || p.AudioModel != "am" || req.Capability != "vision" {
		t.Fatalf("decoded = %+v", req)
	}
	for _, body := range []string{`not json`, `[]`, `{}`, `{"capability":"text"}`, `{"provider":{},"capability":"bad"}`, `{"provider":"x","capability":"text"}`, `{"provider":{},"capability":1}`} {
		if _, err := DecodeTestProviderRequest([]byte(body)); err == nil {
			t.Fatalf("expected error for %s", body)
		}
	}
}

func testProviderService(t *testing.T, client *http.Client, now func() time.Time, limiter *RateLimiter) (*Service, *Service) {
	if client == nil {
		client = NewHTTPClient(true)
	}
	opts := Options{HTTPClient: client, Clock: now, TestTextTimeout: 2 * time.Second, TestVisionTimeout: 2 * time.Second, TestSpeechTimeout: 2 * time.Second}
	if limiter != nil {
		opts.RateLimiter = limiter
	}
	svc := New(opts)
	short := New(Options{HTTPClient: client, Clock: now, RateLimiter: NewRateLimiter(60*time.Second, 30, now), TestTextTimeout: 30 * time.Millisecond, TestVisionTimeout: 30 * time.Millisecond, TestSpeechTimeout: 30 * time.Millisecond})
	return svc, short
}

func TestTestProviderHappyPaths(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var bodies []map[string]any
	var paths []string
	var contentTypes []string
	var speechModel string
	var speechFilename string
	var speechType string
	var speechBytes []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		contentTypes = append(contentTypes, r.Header.Get("Content-Type"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		if r.URL.Path == "/v1/audio/transcriptions" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("parse multipart: %v", err)
				w.WriteHeader(400)
				return
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				t.Errorf("form file: %v", err)
				w.WriteHeader(400)
				return
			}
			speechBytes, _ = io.ReadAll(file)
			speechFilename = header.Filename
			speechType = header.Header.Get("Content-Type")
			speechModel = r.FormValue("model")
			if r.FormValue("model") == "empty-model" {
				_, _ = io.WriteString(w, `{"text": ""}`)
				return
			}
			_, _ = io.WriteString(w, `{"text": "  hello speech  "}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/chat/completions":
			msgs := obj["messages"].([]any)
			first := msgs[0].(map[string]any)
			if first["role"] != "user" {
				t.Errorf("role = %v", first["role"])
			}
			if c, ok := first["content"].(string); ok {
				if c == "hi" {
					_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"  Hi! How can I help?  "}}]}`)
					return
				}
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"a red square"}}]}`)
		case "/v1/audio/transcriptions":
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	svc, _ := testProviderService(t, server.Client(), func() time.Time { return fixedNow }, nil)

	base := TestProviderProvider{APIKey: "sk-test", BaseURL: server.URL + "/v1///", TextModel: "tm", VisionModel: "vm", AudioModel: "am"}
	textRes, apiErr := svc.TestProvider(ctx, "u1", &TestProviderRequest{Provider: base, Capability: "text"})
	if apiErr != nil || !textRes.Success || textRes.Preview != "Hi! How can I help?" || textRes.ErrorCode != nil || textRes.ErrorMessage != nil {
		t.Fatalf("text result = %+v apiErr=%+v", textRes, apiErr)
	}
	if len(bodies) != 1 || bodies[0]["model"] != "tm" || bodies[0]["max_tokens"] != float64(16) || bodies[0]["temperature"] != 0.2 {
		t.Fatalf("text payload = %#v", bodies)
	}
	if paths[0] != "/v1/chat/completions" {
		t.Fatalf("text path = %s", paths[0])
	}
	// 路径尾斜杠必须被 rstrip 掉。
	visionRes, apiErr := svc.TestProvider(ctx, "u1", &TestProviderRequest{Provider: base, Capability: "vision"})
	if apiErr != nil || !visionRes.Success || visionRes.Preview != "a red square" {
		t.Fatalf("vision result = %+v apiErr=%+v", visionRes, apiErr)
	}
	visPayload := bodies[1]
	if visPayload["model"] != "vm" || visPayload["max_tokens"] != float64(16) || visPayload["temperature"] != 0.2 {
		t.Fatalf("vision payload = %#v", visPayload)
	}
	content := visPayload["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["type"] != "text" || content[0].(map[string]any)["text"] != "describe" ||
		content[1].(map[string]any)["type"] != "image_url" ||
		content[1].(map[string]any)["image_url"].(map[string]any)["url"] != TEST_JPEG_DATA_URL {
		t.Fatalf("vision content = %#v", content)
	}

	speechRes, apiErr := svc.TestProvider(ctx, "u1", &TestProviderRequest{Provider: base, Capability: "speech"})
	if apiErr != nil || !speechRes.Success || speechRes.Preview != "hello speech" {
		t.Fatalf("speech result = %+v apiErr=%+v", speechRes, apiErr)
	}
	if speechFilename != "silence.wav" || speechType != "audio/wav" || speechModel != "am" {
		t.Fatalf("speech multipart filename=%q type=%q model=%q", speechFilename, speechType, speechModel)
	}
	if !bytes.Equal(speechBytes, TEST_WAV_BYTES) {
		t.Fatal("speech wav bytes mismatch")
	}
	if !strings.HasPrefix(contentTypes[2], "multipart/form-data; boundary=") {
		t.Fatalf("speech content type = %q", contentTypes[2])
	}
	// 空 transcript 也算成功。
	baseEmpty := base
	baseEmpty.AudioModel = "empty-model"
	speechEmpty, apiErr := svc.TestProvider(ctx, "u1", &TestProviderRequest{Provider: baseEmpty, Capability: "speech"})
	if apiErr != nil || !speechEmpty.Success || speechEmpty.Preview != "" {
		t.Fatalf("empty speech = %+v apiErr=%+v", speechEmpty, apiErr)
	}
	// preview 截断 200 字符。
	longServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		long := strings.Repeat("长", 250)
		body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": long}}}})
		_, _ = w.Write(body)
	}))
	defer longServer.Close()
	longSvc, _ := testProviderService(t, longServer.Client(), func() time.Time { return fixedNow }, nil)
	longRes, apiErr := longSvc.TestProvider(ctx, "u1", &TestProviderRequest{
		Provider: TestProviderProvider{APIKey: "sk-test", BaseURL: longServer.URL, TextModel: "tm"}, Capability: "text",
	})
	if apiErr != nil || !longRes.Success || len([]rune(longRes.Preview)) != 200 {
		t.Fatalf("long preview len=%d res=%+v", len([]rune(longRes.Preview)), longRes)
	}
}

func TestTestProviderErrorsAndRateLimit(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		model, _ := obj["model"].(string)
		switch model {
		case "status-401":
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":"Invalid API key"}`)
		case "status-404":
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":"model not found"}`)
		case "status-400-temp":
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid temperature: only 1 is allowed for this model"}}`)
		case "status-500":
			w.WriteHeader(500)
			_, _ = io.WriteString(w, "boom")
		case "invalid-json":
			_, _ = io.WriteString(w, "not-json")
		case "timeout":
			w.WriteHeader(200)
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"late"}}]}`)
		default:
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		}
	}))
	defer server.Close()
	svc, shortSvc := testProviderService(t, server.Client(), func() time.Time { return fixedNow }, nil)
	base := TestProviderProvider{APIKey: "sk-test", BaseURL: server.URL, TextModel: "tm"}

	resultFor := func(s *Service, model string) *TestProviderResponse {
		p := base
		p.TextModel = model
		res, apiErr := s.TestProvider(ctx, "u1", &TestProviderRequest{Provider: p, Capability: "text"})
		if apiErr != nil {
			t.Fatalf("unexpected apiErr: %+v", apiErr)
		}
		return res
	}
	if res := resultFor(svc, "status-401"); res.Success || res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_AUTH" ||
		res.ErrorMessage == nil || !strings.HasPrefix(*res.ErrorMessage, "401: ") || strings.Contains(*res.ErrorMessage, "sk-test") {
		t.Fatalf("401 result = %+v", res)
	}
	if res := resultFor(svc, "status-404"); res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_MODEL_NOT_FOUND" || !strings.HasPrefix(*res.ErrorMessage, "404: ") {
		t.Fatalf("404 result = %+v", res)
	}
	if res := resultFor(svc, "status-400-temp"); res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_UNKNOWN" {
		t.Fatalf("400 temp result = %+v", res)
	}
	if res := resultFor(svc, "status-500"); res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_UNKNOWN" || *res.ErrorMessage != "500: boom" {
		t.Fatalf("500 result = %+v", res)
	}
	if res := resultFor(svc, "invalid-json"); res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_UNKNOWN" || res.ErrorMessage == nil || *res.ErrorMessage == "" {
		t.Fatalf("invalid-json result = %+v", res)
	}
	if res := resultFor(shortSvc, "timeout"); res.Success || res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_TIMEOUT" {
		t.Fatalf("timeout result = %+v", res)
	}
	// 网络错误：关掉 server 后调用。
	netServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	netURL := netServer.URL
	netServer.Close()
	netSvc, _ := testProviderService(t, &http.Client{Timeout: 2 * time.Second}, func() time.Time { return fixedNow }, nil)
	netRes, apiErr := netSvc.TestProvider(ctx, "u1", &TestProviderRequest{
		Provider: TestProviderProvider{APIKey: "sk-test", BaseURL: netURL, TextModel: "tm"}, Capability: "text",
	})
	if apiErr != nil || netRes.Success || netRes.ErrorCode == nil || *netRes.ErrorCode != "AI_TEST_NETWORK" {
		t.Fatalf("network result = %+v apiErr=%+v", netRes, apiErr)
	}

	// 缺字段：不联网、200 success=false、消息文案精确。
	before := hits.Load()
	pNoKey := TestProviderProvider{BaseURL: server.URL, TextModel: "tm"}
	res, apiErr := svc.TestProvider(ctx, "u2", &TestProviderRequest{Provider: pNoKey, Capability: "text"})
	if apiErr != nil || res.Success || *res.ErrorCode != "AI_TEST_MISSING_FIELDS" || *res.ErrorMessage != "apiKey or baseUrl empty" || res.LatencyMs != 0 {
		t.Fatalf("missing key result = %+v apiErr=%+v", res, apiErr)
	}
	pNoBase := TestProviderProvider{APIKey: "sk", TextModel: "tm"}
	res, _ = svc.TestProvider(ctx, "u2", &TestProviderRequest{Provider: pNoBase, Capability: "text"})
	if res.Success || *res.ErrorCode != "AI_TEST_MISSING_FIELDS" || *res.ErrorMessage != "apiKey or baseUrl empty" {
		t.Fatalf("missing base url result = %+v", res)
	}
	for _, tc := range []struct {
		cap  string
		prov TestProviderProvider
		msg  string
	}{
		{"text", TestProviderProvider{APIKey: "sk", BaseURL: server.URL}, "text model not configured"},
		{"vision", TestProviderProvider{APIKey: "sk", BaseURL: server.URL, VisionModel: ""}, "vision model not configured"},
		{"speech", TestProviderProvider{APIKey: "sk", BaseURL: server.URL, AudioModel: ""}, "speech model not configured"},
	} {
		res, apiErr := svc.TestProvider(ctx, "u2", &TestProviderRequest{Provider: tc.prov, Capability: tc.cap})
		if apiErr != nil || res.Success || res.ErrorCode == nil || *res.ErrorCode != "AI_TEST_MISSING_FIELDS" || *res.ErrorMessage != tc.msg {
			t.Fatalf("%s missing model = %+v apiErr=%+v", tc.cap, res, apiErr)
		}
	}
	if hits.Load() != before {
		t.Fatalf("missing-fields requests should not call upstream: %d → %d", before, hits.Load())
	}

	// 限流：30 次后第 31 次 429；失败请求也计数；60s 窗口严格大于才恢复。
	now := fixedNow
	limiter := NewRateLimiter(60*time.Second, 30, func() time.Time { return now })
	limSvc := New(Options{HTTPClient: server.Client(), Clock: func() time.Time { return now }, RateLimiter: limiter})
	for i := range 30 {
		res, apiErr := limSvc.TestProvider(ctx, "limited", &TestProviderRequest{Provider: pNoKey, Capability: "text"})
		if apiErr != nil || res == nil { // 只断言无 HTTP 错误
			t.Fatalf("call %d apiErr=%+v", i, apiErr)
		}
	}
	if _, apiErr := limSvc.TestProvider(ctx, "limited", &TestProviderRequest{Provider: pNoKey, Capability: "text"}); apiErr == nil || apiErr.Status != 429 || apiErr.Extra["error_code"] != "AI_TEST_RATE_LIMITED" {
		t.Fatalf("31st call should be 429, got %+v", apiErr)
	}
	// 其它用户不受影响。
	if _, apiErr := limSvc.TestProvider(ctx, "other", &TestProviderRequest{Provider: pNoKey, Capability: "text"}); apiErr != nil {
		t.Fatalf("other user err = %+v", apiErr)
	}
	now = fixedNow.Add(60 * time.Second)
	if _, apiErr := limSvc.TestProvider(ctx, "limited", &TestProviderRequest{Provider: pNoKey, Capability: "text"}); apiErr == nil {
		t.Fatal("at exactly 60s window should still be limited")
	}
	now = fixedNow.Add(60*time.Second + time.Millisecond)
	if _, apiErr := limSvc.TestProvider(ctx, "limited", &TestProviderRequest{Provider: pNoKey, Capability: "text"}); apiErr != nil {
		t.Fatalf("after window should recover: %+v", apiErr)
	}
}

type indexChunk struct {
	id      int
	content string
	path    string
	title   string
	section string
	url     string
	vector  []float32
}

func writeAIIndex(t *testing.T, dir, lang string, chunks []indexChunk) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "docs-index."+lang+".sqlite")
	_ = os.Remove(path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE chunks (
		id INTEGER PRIMARY KEY, content TEXT NOT NULL, doc_path TEXT NOT NULL,
		doc_title TEXT, section TEXT, url TEXT, vector BLOB NOT NULL);
		CREATE VIRTUAL TABLE chunks_fts USING fts5(content, doc_title, section, tokenize='trigram');
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`); err != nil {
		t.Fatal(err)
	}
	for _, c := range chunks {
		vec := make([]byte, len(c.vector)*4)
		for i, f := range c.vector {
			binary.LittleEndian.PutUint32(vec[i*4:], math.Float32bits(f))
		}
		if _, err := db.Exec(`INSERT INTO chunks (id, content, doc_path, doc_title, section, url, vector) VALUES (?,?,?,?,?,?,?)`,
			c.id, c.content, c.path, c.title, c.section, c.url, vec); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO chunks_fts(rowid, content, doc_title, section) VALUES (?,?,?,?)`,
			c.id, c.content, c.title, c.section); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO meta VALUES ('dim','2'),('embedding_model','test-model'),('build_time','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
}

func newRAG(t *testing.T, bundledDir string, fetch ragdocs.FetchFunc) *ragdocs.Service {
	t.Helper()
	svc, err := ragdocs.New(ragdocs.Options{
		CacheDir:       filepath.Join(t.TempDir(), "cache"),
		BundledDir:     bundledDir,
		EmbeddingModel: "test-model",
		Fetch:          fetch,
		Now:            func() time.Time { return time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func ragWithChunks(t *testing.T) *ragdocs.Service {
	dir := t.TempDir()
	writeAIIndex(t, dir, "zh", []indexChunk{
		{id: 1, content: "编辑交易通用说明", path: "record/edit.md", title: "交易记录", section: "编辑交易", url: "https://example.test/1", vector: []float32{1, 0}},
		{id: 2, content: "长按要删除的附件图片并确认删除。", path: "record/attachment.md", title: "交易附件", section: "删除附件", url: "https://example.test/2", vector: []float32{0, 1}},
	})
	writeAIIndex(t, dir, "en", []indexChunk{
		{id: 3, content: "Long press an attachment to delete it.", path: "record/attachment.md", title: "Attachments", section: "Delete attachment", url: "https://example.test/en/3", vector: []float32{0, 1}},
	})
	return newRAG(t, dir, nil)
}

func emptyRAG(t *testing.T) *ragdocs.Service {
	return newRAG(t, t.TempDir(), nil)
}

func profileJSON(chatBaseURL string) string {
	b, _ := json.Marshal(map[string]any{
		"providers": []any{map[string]any{
			"id": "p1", "apiKey": "sk-fake", "baseUrl": chatBaseURL,
			"textModel": "m1", "visionModel": "vm1",
		}},
		"binding": map[string]any{"textProviderId": "p1", "visionProviderId": "p1"},
	})
	return string(b)
}

func profileFunc(cfg string) func(context.Context, string) (*string, error) {
	return func(context.Context, string) (*string, error) {
		v := cfg
		return &v, nil
	}
}

func chatDraftsServer(t *testing.T, contentFn func(call int, payload map[string]any) (int, string), captures *[]map[string]any, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		n := int(calls.Add(1))
		mu.Lock()
		if captures != nil {
			*captures = append(*captures, payload)
		}
		mu.Unlock()
		status, body := contentFn(n, payload)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func chatCompletionJSON(content string) string {
	body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}})
	return string(body)
}

func TestAskServiceAndStream(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)

	// 1) 无 provider 先于空索引：400 AI_NO_CHAT_PROVIDER。
	noProvSvc := New(Options{RAG: emptyRAG(t), EmbeddingAPIKey: "emb"})
	_, apiErr := noProvSvc.PrepareAsk(ctx, "u1", AskRequest{Query: "怎么开 2FA", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 400 || apiErr.Extra["error_code"] != "AI_NO_CHAT_PROVIDER" {
		t.Fatalf("no provider apiErr = %+v", apiErr)
	}
	if apiErr.Message != "user has no ai_config (kind=text)" {
		t.Fatalf("no provider message = %q", apiErr.Message)
	}

	var embedRequests []map[string]any
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer emb-key" {
			t.Errorf("embed request path=%s auth=%s", r.URL.Path, r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		embedRequests = append(embedRequests, obj)
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.0, 1.0]}]}`)
	}))
	defer embedServer.Close()

	chatCalls := atomic.Int32{}
	var chatPayloads []map[string]any
	chatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		chatCalls.Add(1)
		chatPayloads = append(chatPayloads, obj)
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("chat accept = %q", r.Header.Get("Accept"))
		}
		flusher, _ := w.(http.Flusher)
		for _, chunk := range []string{"长按", "删除"} {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+chunk+"\"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer chatServer.Close()

	cfg := profileJSON(chatServer.URL + "/v1")
	// 2) 有 provider 但空索引 → 503 AI_DOCS_INDEX_EMPTY。
	emptyIdxSvc := New(Options{
		RAG: emptyRAG(t), ProfileReader: profileFunc(cfg),
		EmbeddingBaseURL: embedServer.URL + "/v1", EmbeddingAPIKey: "emb-key", EmbeddingModel: "fake-embed",
		EmbeddingHTTPClient: embedServer.Client(), Clock: func() time.Time { return fixedNow },
	})
	_, apiErr = emptyIdxSvc.PrepareAsk(ctx, "u1", AskRequest{Query: "删除附件", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 503 || apiErr.Extra["error_code"] != "AI_DOCS_INDEX_EMPTY" ||
		apiErr.Message != "docs index for lang='zh' not loaded; check server data dir" {
		t.Fatalf("empty index apiErr = %+v", apiErr)
	}
	if len(embedRequests) != 0 {
		t.Fatalf("embed should not be called when index empty")
	}

	// 3) 有 provider + 索引但 EMBEDDING_API_KEY 为空 → 503 AI_EMBEDDING_UNAVAILABLE。
	rag := ragWithChunks(t)
	noEmbSvc := New(Options{
		RAG: rag, ProfileReader: profileFunc(cfg), EmbeddingAPIKey: "",
		EmbeddingBaseURL: embedServer.URL + "/v1", EmbeddingHTTPClient: embedServer.Client(), Clock: func() time.Time { return fixedNow },
	})
	_, apiErr = noEmbSvc.PrepareAsk(ctx, "u1", AskRequest{Query: "删除附件", Locale: "zh-CN"})
	if apiErr == nil || apiErr.Status != 503 || apiErr.Extra["error_code"] != "AI_EMBEDDING_UNAVAILABLE" ||
		apiErr.Message != EmbeddingUnavailableMessage {
		t.Fatalf("embedding unavailable apiErr = %+v", apiErr)
	}

	// 4) happy path：embedding → hybrid 检索 → SSE 帧序列。
	imgCache := attach.NewImageCache(nil, "", func() time.Time { return fixedNow }, attach.DefaultImageCacheTTL)
	svc := New(Options{
		RAG: rag, ProfileReader: profileFunc(cfg),
		EmbeddingBaseURL: embedServer.URL + "/v1", EmbeddingAPIKey: "emb-key", EmbeddingModel: "fake-embed",
		EmbeddingHTTPClient: embedServer.Client(), HTTPClient: chatServer.Client(),
		Clock: func() time.Time { return fixedNow }, ImageCache: imgCache, StreamTimeout: 2 * time.Second,
	})
	if svc.ImageCache() != imgCache {
		t.Fatal("ImageCache() should return injected cache")
	}
	run, apiErr := svc.PrepareAsk(ctx, "u1", AskRequest{Query: "如何删除附件", Locale: "zh"})
	if apiErr != nil {
		t.Fatalf("prepare ask err = %+v", apiErr)
	}
	if len(embedRequests) != 1 || embedRequests[0]["model"] != "fake-embed" || embedRequests[0]["input"] != "如何删除附件" {
		t.Fatalf("embed requests = %#v", embedRequests)
	}
	var frames []string
	if err := run.Run(ctx, func(frame []byte) error {
		frames = append(frames, string(frame))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantFrames := []string{
		"data: {\"type\": \"chunk\", \"text\": \"长按\"}\n\n",
		"data: {\"type\": \"chunk\", \"text\": \"删除\"}\n\n",
		"data: {\"type\": \"sources\", \"items\": [{\"doc_path\": \"record/attachment.md\", \"doc_title\": \"交易附件\", \"section\": \"删除附件\", \"url\": \"https://example.test/2\"}, {\"doc_path\": \"record/edit.md\", \"doc_title\": \"交易记录\", \"section\": \"编辑交易\", \"url\": \"https://example.test/1\"}]}\n\n",
		"data: {\"type\": \"done\"}\n\n",
	}
	if strings.Join(frames, "") != strings.Join(wantFrames, "") {
		t.Fatalf("frames mismatch:\n%q\nwant\n%q", strings.Join(frames, ""), strings.Join(wantFrames, ""))
	}
	if len(chatPayloads) != 1 {
		t.Fatalf("chat payload count = %d", len(chatPayloads))
	}
	cp := chatPayloads[0]
	if cp["model"] != "m1" || cp["stream"] != true || cp["temperature"] != 0.3 {
		t.Fatalf("chat payload = %#v", cp)
	}
	msgs := cp["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("chat messages = %#v", msgs)
	}
	userPrompt := msgs[1].(map[string]any)["content"].(string)
	if !strings.Contains(userPrompt, "### [1] 交易附件 — 删除附件") || !strings.Contains(userPrompt, "长按要删除的附件图片并确认删除。") ||
		!strings.Contains(userPrompt, "## 用户问题\n\n如何删除附件") {
		t.Fatalf("ask user prompt = %s", userPrompt)
	}

	// 5) provider 流中错误 → 200 流内 error 事件（没有 sources/done）。
	errChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "{\"error\":\""+strings.Repeat("x", 300)+"\"}")
	}))
	defer errChat.Close()
	errSvc := New(Options{
		RAG: rag, ProfileReader: profileFunc(profileJSON(errChat.URL)),
		EmbeddingBaseURL: embedServer.URL + "/v1", EmbeddingAPIKey: "emb-key", EmbeddingModel: "fake-embed",
		EmbeddingHTTPClient: embedServer.Client(), HTTPClient: errChat.Client(), Clock: func() time.Time { return fixedNow },
	})
	run2, apiErr := errSvc.PrepareAsk(ctx, "u1", AskRequest{Query: "删除附件", Locale: "zh"})
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	frames = nil
	if err := run2.Run(ctx, func(frame []byte) error { frames = append(frames, string(frame)); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || !strings.HasPrefix(frames[0], "data: {\"type\": \"error\", \"error_code\": \"AI_PROVIDER_ERROR\", \"message\": \"provider p1 returned 401: ") {
		t.Fatalf("error frames = %q", frames)
	}
	var errEvt map[string]any
	_ = json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(frames[0], "data: "), "\n\n")), &errEvt)
	if len([]rune(errEvt["message"].(string))) != 200 {
		t.Fatalf("error message truncation len=%d", len([]rune(errEvt["message"].(string))))
	}

	// 6) yield 错误原样返回。
	run3, _ := svc.PrepareAsk(ctx, "u1", AskRequest{Query: "删除附件", Locale: "zh"})
	sentinel := errors.New("client disconnected")
	if err := run3.Run(ctx, func(frame []byte) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("yield err = %v", err)
	}
}

func TestDocsIndexStatusService(t *testing.T) {
	ctx := context.Background()
	var fetchCalls atomic.Int32
	dir := t.TempDir()
	writeAIIndex(t, dir, "zh", []indexChunk{{id: 1, content: "doc", path: "p", title: "T", section: "S", url: "u", vector: []float32{1, 0}}})
	writeAIIndex(t, dir, "en", []indexChunk{{id: 2, content: "doc en", path: "p", title: "T", section: "S", url: "u", vector: []float32{1, 0}}})
	rag := newRAG(t, dir, func(ctx context.Context, filename string) ([]byte, error) {
		fetchCalls.Add(1)
		return nil, errors.New("remote down")
	})
	svc := New(Options{RAG: rag, Clock: func() time.Time { return time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC) }})
	st, apiErr := svc.DocsIndexStatus(ctx, false)
	if apiErr != nil || fetchCalls.Load() != 0 || st.Languages.Zh.ChunkCount != 1 || st.Languages.En.ChunkCount != 1 {
		t.Fatalf("status=%+v apiErr=%+v fetch=%d", st, apiErr, fetchCalls.Load())
	}
	raw, _ := json.Marshal(st)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	for _, key := range []string{"source", "corpus_hash", "embedding_model", "languages", "last_checked_at", "last_updated_at", "last_error", "remote_corpus_hash", "is_latest"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("status missing %s: %s", key, raw)
		}
	}
	if len(parsed) != 9 {
		t.Fatalf("status keys = %d: %s", len(parsed), raw)
	}
	// check_latest=true：失败仍返回状态（last_error 更新）。
	st2, apiErr := svc.DocsIndexStatus(ctx, true)
	if apiErr != nil || fetchCalls.Load() != 1 || st2.LastError == nil || !strings.Contains(*st2.LastError, "remote down") || st2.IsLatest != nil {
		t.Fatalf("check latest status = %+v apiErr=%+v fetch=%d", st2, apiErr, fetchCalls.Load())
	}
}

func TestParseTxImageAndText(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	st := newTestStore(t)
	mustExec(t, st, `INSERT INTO users (id, email, password_hash, created_at) VALUES ('u1','u1@test.com','x','2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO ledgers (id, user_id, external_id, name, currency, month_start_day, created_at) VALUES ('l1','u1','led1','L1','CNY',1,'2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO ledger_members (ledger_id, user_id, role, joined_at) VALUES ('l1','u1','owner','2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO user_category_projection (user_id, sync_id, name, kind, parent_name) VALUES
		('u1','c1','Food','expense',NULL),('u1','c2','餐饮','expense','Food'),('u1','c3','交通','expense',NULL)`)
	mustExec(t, st, `INSERT INTO user_account_projection (user_id, sync_id, name, currency, hidden) VALUES
		('u1','a1','微信','CNY',0),('u1','a2','Chase','USD',0),('u1','a3','隐藏账户','CNY',1)`)

	var captures []map[string]any
	var calls atomic.Int32
	mode := "drafts"
	chatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		captures = append(captures, payload)
		n := calls.Add(1)
		switch mode {
		case "drafts":
			content := `{"tx_drafts":[{"type":"expense","amount":35,"happened_at":"2026-05-06T12:30:00Z","category_name":"餐饮","account_name":"微信","note":"星巴克","tags":["商务"],"confidence":"high","currency":"$"}],"ignored":true}`
			_, _ = io.WriteString(w, chatCompletionJSON(content))
		case "empty":
			_, _ = io.WriteString(w, chatCompletionJSON(`{"tx_drafts": []}`))
		case "schema-list":
			_, _ = io.WriteString(w, chatCompletionJSON(`[{"type":"expense"}]`))
		case "schema-long":
			long := strings.Repeat("x", 1500)
			_, _ = io.WriteString(w, chatCompletionJSON(`{"tx_drafts": 1, "pad": "`+long+`"}`))
		case "parse-fail":
			_, _ = io.WriteString(w, chatCompletionJSON("this is not json at all, really"))
		case "parse-fail-long":
			long := strings.Repeat("y", 1500)
			_, _ = io.WriteString(w, chatCompletionJSON(long))
		case "provider-401":
			w.WriteHeader(401)
			_, _ = io.WriteString(w, strings.Repeat("e", 300))
		case "bad-json":
			_, _ = io.WriteString(w, "not-json")
		case "empty-choices":
			_, _ = io.WriteString(w, `{"choices":[]}`)
		}
		_ = n
	}))
	defer chatServer.Close()

	profile := profileJSON(chatServer.URL)
	svc := New(Options{
		Store: st, ProfileReader: profileFunc(profile), HTTPClient: chatServer.Client(),
		Clock: func() time.Time { return fixedNow }, EmbeddingAPIKey: "unused",
	})
	imgCache := svc.ImageCache()

	// mime 校验先于 size/provider。
	res, apiErr := svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("x"), ContentType: "text/plain", Locale: "zh"})
	if res != nil || apiErr == nil || apiErr.Status != 400 || apiErr.Extra["error_code"] != "AI_IMAGE_TYPE_INVALID" ||
		apiErr.Message != "unsupported image type: 'text/plain'; allowed: ['image/gif', 'image/jpeg', 'image/png', 'image/webp']" {
		t.Fatalf("bad mime apiErr = %+v", apiErr)
	}
	// size 严格大于 5MiB。
	tooBig := make([]byte, 5*1024*1024+1)
	_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: tooBig, ContentType: "image/jpeg"})
	if apiErr == nil || apiErr.Status != 413 || apiErr.Extra["error_code"] != "AI_IMAGE_TOO_LARGE" ||
		apiErr.Message != "image size 5242881 exceeds 5MB" {
		t.Fatalf("too large apiErr = %+v", apiErr)
	}
	// 恰好 5MiB 通过 size 校验，进入 provider 解析；这里喂 text-only profile 期望 NO_VISION。
	textOnly := `{"providers":[{"id":"p1","apiKey":"sk","baseUrl":"http://x/v1","textModel":"m1"}],"binding":{"textProviderId":"p1"}}`
	noVisionSvc := New(Options{Store: st, ProfileReader: profileFunc(textOnly), HTTPClient: chatServer.Client(), Clock: func() time.Time { return fixedNow }})
	fiveMiB := make([]byte, 5*1024*1024)
	_, apiErr = noVisionSvc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: fiveMiB, ContentType: "image/jpeg"})
	if apiErr == nil || apiErr.Status != 400 || apiErr.Extra["error_code"] != "AI_NO_VISION_PROVIDER" {
		t.Fatalf("5MiB boundary apiErr = %+v", apiErr)
	}
	// 大小写 mime 归一化后仍合法。
	imgBytes := []byte("\xff\xd8\xff\xe0fake-jpeg")
	res, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: imgBytes, ContentType: "IMAGE/JPEG", LedgerID: new("led1"), Locale: "zh"})
	if apiErr != nil {
		t.Fatalf("happy parse image err = %+v", apiErr)
	}
	if len(res.TxDrafts) != 1 || res.ImageID == "" || len(res.ImageID) != 32 {
		t.Fatalf("parse image result = %+v", res)
	}
	d := res.TxDrafts[0]
	if d.Type != "expense" || d.Amount != 35 || d.Currency != "USD" || d.Note != "星巴克" || d.Confidence != "high" || len(d.Tags) != 1 {
		t.Fatalf("draft = %+v", d)
	}
	if cached, mime, ok := imgCache.PeekImage("u1", res.ImageID); !ok || mime != "image/jpeg" || !bytes.Equal(cached, imgBytes) {
		t.Fatalf("image cache peek ok=%v mime=%q", ok, mime)
	}
	if _, _, ok := imgCache.PeekImage("u2", res.ImageID); ok {
		t.Fatal("image cache must isolate users")
	}
	// 请求体：vision model + data URL + 账本上下文 prompt。
	if len(captures) != 1 {
		t.Fatalf("captures = %d", len(captures))
	}
	payload := captures[0]
	if payload["model"] != "vm1" || payload["response_format"] != nil {
		// attempt0 带 response_format，由 calls[0] 确认非 nil 即可；这里只检查 model。
	}
	if payload["model"] != "vm1" {
		t.Fatalf("vision model = %v", payload["model"])
	}
	msgContent := payload["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(msgContent) != 2 || msgContent[0].(map[string]any)["type"] != "image_url" {
		t.Fatalf("image content = %#v", msgContent)
	}
	dataURL := msgContent[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(dataURL, "data:image/jpeg;base64,") {
		t.Fatalf("data url = %q", dataURL)
	}
	decoded, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, "data:image/jpeg;base64,"))
	if !bytes.Equal(decoded, imgBytes) {
		t.Fatal("data url bytes mismatch")
	}
	prompt := msgContent[1].(map[string]any)["text"].(string)
	for _, want := range []string{
		"当前时间:2026-08-12T00:00:00+00:00",
		"账本可用类目:交通, 餐饮",
		"账本可用账户:Chase(USD), 微信",
		"账本主币种:CNY;账本内已有外币账户:USD",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("image prompt missing %q:\n%s", want, prompt)
		}
	}

	// 空 drafts 仍缓存 image，响应 tx_drafts 为 []。
	mode = "empty"
	res, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/png", Locale: "zh"})
	if apiErr != nil || res.TxDrafts == nil || len(res.TxDrafts) != 0 || res.ImageID == "" {
		t.Fatalf("empty drafts result=%+v apiErr=%+v", res, apiErr)
	}
	encoded, _ := json.Marshal(res)
	if !strings.Contains(string(encoded), `"tx_drafts":[]`) {
		t.Fatalf("empty drafts json = %s", encoded)
	}
	if _, mime, ok := imgCache.PeekImage("u1", res.ImageID); !ok || mime != "image/png" {
		t.Fatalf("empty drafts image not cached: %v %q", ok, mime)
	}

	// schema invalid：顶层 list → 422，raw 为 Python dumps 文本。
	mode = "schema-list"
	_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/gif"})
	if apiErr == nil || apiErr.Status != 422 || apiErr.Extra["error_code"] != "AI_SCHEMA_INVALID" ||
		apiErr.Message != "expected JSON object with `tx_drafts` key, got list" || apiErr.Extra["raw"] != `[{"type": "expense"}]` {
		t.Fatalf("schema list apiErr = %+v", apiErr)
	}
	// schema invalid raw 截断 1000（保留键序、Python 默认空格）。
	mode = "schema-long"
	_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/webp"})
	if apiErr == nil || apiErr.Status != 422 || apiErr.Extra["error_code"] != "AI_SCHEMA_INVALID" {
		t.Fatalf("schema long apiErr = %+v", apiErr)
	}
	rawStr := apiErr.Extra["raw"].(string)
	if len([]rune(rawStr)) != 1000 || !strings.HasPrefix(rawStr, `{"tx_drafts": 1, "pad": "xxx`) || !strings.Contains(apiErr.Message, "['tx_drafts', 'pad']") {
		t.Fatalf("schema long raw prefix=%q len=%d msg=%q", rawStr[:40], len([]rune(rawStr)), apiErr.Message)
	}

	// parse failed：两次均失败 → 422 AI_PARSE_FAILED，raw 为 content，message ≤200。
	calls.Store(0)
	captures = nil
	mode = "parse-fail-long"
	_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/jpeg"})
	if apiErr == nil || apiErr.Status != 422 || apiErr.Extra["error_code"] != "AI_PARSE_FAILED" {
		t.Fatalf("parse failed apiErr = %+v", apiErr)
	}
	if len([]rune(apiErr.Message)) > 200 || !strings.Contains(apiErr.Message, "LLM did not return parseable JSON (attempt 2)") {
		t.Fatalf("parse failed message = %q", apiErr.Message)
	}
	rawStr = apiErr.Extra["raw"].(string)
	if len([]rune(rawStr)) != 1000 || rawStr != strings.Repeat("y", 1000) {
		t.Fatalf("parse failed raw len=%d", len([]rune(rawStr)))
	}
	if calls.Load() != 2 || len(captures) != 2 {
		t.Fatalf("parse retry calls=%d captures=%d", calls.Load(), len(captures))
	}
	if captures[0]["response_format"] == nil || captures[1]["response_format"] != nil {
		t.Fatalf("response_format attempt differences: %#v / %#v", captures[0]["response_format"], captures[1]["response_format"])
	}
	if captures[0]["temperature"] != 0.2 || captures[1]["temperature"] != 0.05 {
		t.Fatalf("temperatures = %v / %v", captures[0]["temperature"], captures[1]["temperature"])
	}

	// provider HTTP 错误 → 502 AI_PROVIDER_ERROR message ≤200。
	mode = "provider-401"
	_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/jpeg"})
	if apiErr == nil || apiErr.Status != 502 || apiErr.Extra["error_code"] != "AI_PROVIDER_ERROR" || len([]rune(apiErr.Message)) > 200 ||
		!strings.Contains(apiErr.Message, "provider p1 returned 401") {
		t.Fatalf("provider 401 apiErr = %+v", apiErr)
	}
	// 非法响应 JSON / choices=[] → 500。
	for _, m := range []string{"bad-json", "empty-choices"} {
		mode = m
		_, apiErr = svc.ParseTxImage(ctx, "u1", ParseTxImageInput{ImageBytes: []byte("img"), ContentType: "image/jpeg"})
		if apiErr == nil || apiErr.Status != 500 || apiErr.Code != "INTERNAL_ERROR" {
			t.Fatalf("%s apiErr = %+v", m, apiErr)
		}
	}

	// parse-tx-text：无 provider → 400 AI_NO_CHAT_PROVIDER。
	noProv := New(Options{Store: st, ProfileReader: profileFunc(""), Clock: func() time.Time { return fixedNow }})
	_, apiErr = noProv.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "午饭 35"})
	if apiErr == nil || apiErr.Status != 400 || apiErr.Extra["error_code"] != "AI_NO_CHAT_PROVIDER" {
		t.Fatalf("text no provider = %+v", apiErr)
	}
	// happy path（带 ledger 上下文与自定义 prompt）。
	customProfile := `{"providers":[{"id":"p1","apiKey":"sk","baseUrl":"` + chatServer.URL + `","textModel":"m1"}],"binding":{"textProviderId":"p1"},"parseTxTextPrompt":"请提取:{TEXT}|{CATEGORIES}|{ACCOUNTS}|{CURRENCY_HINT}|{SCHEMA}"}`
	customSvc := New(Options{Store: st, ProfileReader: profileFunc(customProfile), HTTPClient: chatServer.Client(), Clock: func() time.Time { return fixedNow }})
	mode = "drafts"
	captures = nil
	calls.Store(0)
	textRes, apiErr := customSvc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "午饭 35 元", LedgerID: new("led1"), Locale: "zh"})
	if apiErr != nil || len(textRes.TxDrafts) != 1 || textRes.TxDrafts[0].Amount != 35 {
		t.Fatalf("parse text result=%+v apiErr=%+v", textRes, apiErr)
	}
	if len(captures) != 1 {
		t.Fatalf("text captures = %d", len(captures))
	}
	textPrompt := captures[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.HasPrefix(textPrompt, "请提取:午饭 35 元|交通, 餐饮|Chase(USD), 微信|账本主币种:CNY;账本内已有外币账户:USD|") ||
		!strings.Contains(textPrompt, "`currency`") || captures[0]["model"] != "m1" {
		t.Fatalf("text prompt = %s", textPrompt)
	}
	// 默认 en prompt。
	captures = nil
	mode = "drafts"
	enProfile := `{"providers":[{"id":"p1","apiKey":"sk","baseUrl":"` + chatServer.URL + `","textModel":"m1"}],"binding":{"textProviderId":"p1"}}`
	enSvc := New(Options{Store: st, ProfileReader: profileFunc(enProfile), HTTPClient: chatServer.Client(), Clock: func() time.Time { return fixedNow }})
	_, apiErr = enSvc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "lunch 35", Locale: "en"})
	if apiErr != nil || len(captures) != 1 {
		t.Fatalf("en parse text apiErr=%+v captures=%d", apiErr, len(captures))
	}
	enPrompt := captures[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(enPrompt, "Text:\nlunch 35") || !strings.Contains(enPrompt, "Ledger base currency: CNY") {
		t.Fatalf("en text prompt = %s", enPrompt)
	}
	// schema invalid / parse failed / provider error 映射复用。
	mode = "schema-list"
	_, apiErr = svc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "x", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 422 || apiErr.Extra["error_code"] != "AI_SCHEMA_INVALID" || apiErr.Extra["raw"] != `[{"type": "expense"}]` {
		t.Fatalf("text schema invalid = %+v", apiErr)
	}
	mode = "parse-fail"
	_, apiErr = svc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "x", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 422 || apiErr.Extra["error_code"] != "AI_PARSE_FAILED" || apiErr.Extra["raw"] != "this is not json at all, really" {
		t.Fatalf("text parse failed = %+v", apiErr)
	}
	mode = "provider-401"
	_, apiErr = svc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "x", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 502 || apiErr.Extra["error_code"] != "AI_PROVIDER_ERROR" {
		t.Fatalf("text provider error = %+v", apiErr)
	}
	// 自定义模板未知占位符 → 500 且不调用 provider。
	badPromptProfile := `{"providers":[{"id":"p1","apiKey":"sk","baseUrl":"` + chatServer.URL + `","textModel":"m1"}],"binding":{"textProviderId":"p1"},"parseTxTextPrompt":"{BOGUS}"}`
	badPromptSvc := New(Options{Store: st, ProfileReader: profileFunc(badPromptProfile), HTTPClient: chatServer.Client(), Clock: func() time.Time { return fixedNow }})
	calls.Store(0)
	_, apiErr = badPromptSvc.ParseTxText(ctx, "u1", ParseTxTextInput{Text: "x", Locale: "zh"})
	if apiErr == nil || apiErr.Status != 500 || calls.Load() != 0 {
		t.Fatalf("bad custom prompt apiErr=%+v calls=%d", apiErr, calls.Load())
	}
}

func TestParseTxImageMultipartHelpersAndMapError(t *testing.T) {
	// multipart helper 用于离线构造测试请求（路由层负责解析）。
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("image", "x.jpg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("abc"))
	_ = w.Close()
	if !strings.Contains(buf.String(), "name=\"image\"") {
		t.Fatal("multipart helper failed")
	}

	// MapError 通用映射。
	if got := MapError(&NoChatProviderError{Message: "m"}); got.Status != 400 || got.Extra["error_code"] != "AI_NO_CHAT_PROVIDER" || got.Message != "m" {
		t.Fatalf("map no chat = %+v", got)
	}
	if got := MapError(&NoVisionProviderError{Message: "v"}); got.Status != 400 || got.Extra["error_code"] != "AI_NO_VISION_PROVIDER" {
		t.Fatalf("map no vision = %+v", got)
	}
	long := strings.Repeat("r", 1200)
	if got := MapError(&JSONParseFailedError{Message: strings.Repeat("m", 300), RawContent: long}); got.Status != 422 ||
		got.Extra["error_code"] != "AI_PARSE_FAILED" || len([]rune(got.Message)) != 200 || len([]rune(got.Extra["raw"].(string))) != 1000 {
		t.Fatalf("map json = %+v", got)
	}
	if got := MapError(&ChatProviderError{Message: strings.Repeat("c", 300)}); got.Status != 502 || len([]rune(got.Message)) != 200 || got.Extra["error_code"] != "AI_PROVIDER_ERROR" {
		t.Fatalf("map chat = %+v", got)
	}
	if got := MapError(&EmbeddingUnavailableError{Message: EmbeddingUnavailableMessage}); got.Status != 503 || got.Extra["error_code"] != "AI_EMBEDDING_UNAVAILABLE" {
		t.Fatalf("map embed = %+v", got)
	}
	if got := MapError(errors.New("unknown")); got.Status != 500 || got.Code != "INTERNAL_ERROR" {
		t.Fatalf("map unknown = %+v", got)
	}
}
