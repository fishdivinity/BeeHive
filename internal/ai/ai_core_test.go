package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/ragdocs"
)

//go:fix inline
func strPtr(s string) *string { return new(s) }

func TestPromptTemplatesAndHints(t *testing.T) {
	now := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	chunks := []ragdocs.RetrievedChunk{
		{Chunk: ragdocs.DocChunk{ID: 1, DocTitle: "2FA 启用", Section: "开启步骤", Content: "  在设置里点开 2FA。  \n"}, Score: 0.9},
		{Chunk: ragdocs.DocChunk{ID: 2, DocTitle: "交易附件", Section: "", Content: "长按删除附件"}, Score: 0.5},
	}
	msgs := BuildAskMessages("怎么开 2FA", chunks, "zh")
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[1].Role != "user" {
		t.Fatalf("ask messages shape = %+v", msgs)
	}
	sys, _ := msgs[0].Content.(string)
	if !strings.Contains(sys, "你是 BeeCount(蜜蜂记账)的助手") || !strings.Contains(sys, "必须用中文回答") {
		t.Fatalf("zh system = %q", sys)
	}
	user, _ := msgs[1].Content.(string)
	wantUser := "## 相关文档\n\n### [1] 2FA 启用 — 开启步骤\n在设置里点开 2FA。\n\n### [2] 交易附件\n长按删除附件\n\n## 用户问题\n\n怎么开 2FA"
	if user != wantUser {
		t.Fatalf("zh user prompt mismatch:\n%q\nwant:\n%q", user, wantUser)
	}
	enMsgs := BuildAskMessages("how to delete", nil, "en")
	enUser := enMsgs[1].Content.(string)
	if enUser != "## Relevant Docs\n\n(no relevant docs found)\n\n## User Question\n\nhow to delete" {
		t.Fatalf("en empty prompt = %q", enUser)
	}
	if !strings.Contains(enMsgs[0].Content.(string), "You are the assistant for BeeCount") {
		t.Fatalf("en system = %q", enMsgs[0].Content)
	}
	zhEmpty := BuildAskMessages("q", nil, "zh-CN")
	if !strings.Contains(zhEmpty[1].Content.(string), "(没找到相关文档)") {
		t.Fatalf("zh empty prompt = %q", zhEmpty[1].Content)
	}

	// 分类/账户 hint。
	if got := FormatCategoriesHint(nil); got != "(none — leave category_name empty for user to pick)" {
		t.Fatalf("empty cat hint = %q", got)
	}
	if got := FormatCategoriesHint([]string{"餐饮", "", "交通"}); got != "餐饮, 交通" {
		t.Fatalf("cat hint = %q", got)
	}
	if got := FormatAccountsHint(nil, "CNY"); got != "(none — leave account_name empty for user to pick)" {
		t.Fatalf("empty acct hint = %q", got)
	}
	accts := []AccountHint{{Name: "微信", Currency: "CNY"}, {Name: "Chase", Currency: "USD"}, {Name: "旧账户"}}
	if got := FormatAccountsHint(accts, "CNY"); got != "微信, Chase(USD), 旧账户" {
		t.Fatalf("acct hint = %q", got)
	}
	if got := FormatCurrencyHint([]AccountHint{{Name: "微信", Currency: "CNY"}}, "CNY", true); got != "账本主币种:CNY" {
		t.Fatalf("currency hint = %q", got)
	}
	if got := FormatCurrencyHint(accts, "CNY", true); got != "账本主币种:CNY;账本内已有外币账户:USD" {
		t.Fatalf("foreign currency hint = %q", got)
	}
	enHint := FormatCurrencyHint(accts, "CNY", false)
	if !strings.HasPrefix(enHint, "Ledger base currency: CNY") || !strings.Contains(enHint, "USD") {
		t.Fatalf("en currency hint = %q", enHint)
	}

	// 图片 messages：image_url 在前、text 在后。
	imgMsgs, err := BuildParseTxImageMessages([]string{"餐饮"}, accctsOr(accts), "CNY", now, "zh", "data:image/jpeg;base64,AAAA", nil)
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := imgMsgs[0].Content.([]ContentPart)
	if !ok || len(parts) != 2 || parts[0].Type != "image_url" || parts[0].ImageURL != "data:image/jpeg;base64,AAAA" || parts[1].Type != "text" {
		t.Fatalf("image content = %+v", imgMsgs[0].Content)
	}
	imgText := parts[1].Text
	for _, want := range []string{
		"当前时间:2026-08-12T00:00:00+00:00",
		"账本可用类目:餐饮",
		"账本可用账户:微信, Chase(USD), 旧账户",
		"账本主币种:CNY;账本内已有外币账户:USD",
		"正确:`{\"tx_drafts\": [{...}, {...}]}`",
		"只输出 JSON,不要前后加任何解释文字。",
	} {
		if !strings.Contains(imgText, want) {
			t.Fatalf("image prompt missing %q:\n%s", want, imgText)
		}
	}
	explicitMsgs, err := BuildParseTxImageMessages(nil, nil, "CNY", now, "en", "data:image/png;base64,BB", nil)
	if err != nil {
		t.Fatal(err)
	}
	enImgText := explicitMsgs[0].Content.([]ContentPart)[1].Text
	for _, want := range []string{
		"Current time: 2026-08-12T00:00:00+00:00",
		"Available categories in this ledger: (none — leave category_name empty for user to pick)",
		"Available accounts in this ledger: (none — leave account_name empty for user to pick)",
		"Ledger base currency: CNY",
		"STRICT OUTPUT FORMAT",
	} {
		if !strings.Contains(enImgText, want) {
			t.Fatalf("en image prompt missing %q:\n%s", want, enImgText)
		}
	}

	// 文本 prompt + 自定义模板（缺 CURRENCY_HINT 仍保留 schema 注入块）。
	textMsgs, err := BuildParseTxTextMessages("午饭 35", []string{"餐饮"}, []AccountHint{{Name: "微信", Currency: "CNY"}}, "CNY", now, "zh", nil)
	if err != nil {
		t.Fatal(err)
	}
	textPrompt, _ := textMsgs[0].Content.(string)
	for _, want := range []string{"文本:\n午饭 35", "账本主币种:CNY", "`currency`", "只输出 JSON"} {
		if !strings.Contains(textPrompt, want) {
			t.Fatalf("text prompt missing %q", want)
		}
	}
	custom := "只提取金额:{TEXT}\n{SCHEMA}"
	customMsgs, err := BuildParseTxTextMessages("午饭 35", []string{"餐饮"}, []AccountHint{{Name: "微信", Currency: "CNY"}}, "CNY", now, "zh", &custom)
	if err != nil {
		t.Fatal(err)
	}
	customPrompt := customMsgs[0].Content.(string)
	if !strings.Contains(customPrompt, "午饭 35") || strings.Contains(customPrompt, "账本主币种:CNY") || !strings.Contains(customPrompt, "`currency`") {
		t.Fatalf("custom prompt = %s", customPrompt)
	}
	// 未知占位符 / 畸形括号返回错误（上游未捕获 500）。
	if _, err := BuildParseTxTextMessages("x", nil, nil, "CNY", now, "zh", new("{UNKNOWN}")); err == nil {
		t.Fatal("unknown placeholder should error")
	}
	if _, err := BuildParseTxImageMessages(nil, nil, "CNY", now, "zh", "data:x", new("bad {")); err == nil {
		t.Fatal("bad brace should error")
	}
}

func accctsOr(a []AccountHint) []AccountHint { return a }

func TestFormatPythonFloatAndJSONDump(t *testing.T) {
	cases := map[float64]string{
		35:                   "35.0",
		35.5:                 "35.5",
		0:                    "0.0",
		math.Copysign(0, -1): "-0.0",
		0.0001:               "0.0001",
		1e-5:                 "1e-05",
		1e15:                 "1000000000000000.0",
		1e16:                 "1e+16",
		1000000:              "1000000.0",
		1234.5:               "1234.5",
		-42.25:               "-42.25",
	}
	for in, want := range cases {
		if got := FormatPythonFloat(in); got != want {
			t.Fatalf("FormatPythonFloat(%v)=%q want %q", in, got, want)
		}
	}
	if got := FormatPythonFloat(math.Inf(1)); got != "Infinity" {
		t.Fatalf("inf = %q", got)
	}
	obj := NewObject().Set("type", "chunk").Set("text", "你好\"\n").Set("n", 35.0)
	raw, err := DumpPythonJSON(obj, false)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type": "chunk", "text": "你好\"\n", "n": 35.0}`
	if string(raw) != want {
		t.Fatalf("dump = %s want %s", raw, want)
	}
	ascii, _ := DumpPythonJSON(NewObject().Set("x", "中"), true)
	if string(ascii) != `{"x": "\u4e2d"}` {
		t.Fatalf("ascii dump = %s", ascii)
	}
	if got := pythonRepr("it's"); got != `"it's"` {
		t.Fatalf("repr quote = %s", got)
	}
	if got := pythonRepr([]string{"a", "b"}); got != "['a', 'b']" {
		t.Fatalf("repr list = %s", got)
	}
}

func TestResolveProviders(t *testing.T) {
	cfgJSON := `{
		"providers": [
			{"id": "p1", "name": "P1", "apiKey": "sk-1", "baseUrl": "https://example.com/v1///", "textModel": "tm", "visionModel": "vm"},
			{"id": "p2", "apiKey": "sk-2", "baseUrl": "https://example.com/v2", "textModel": "tm2"}
		],
		"binding": {"textProviderId": "p1", "visionProviderId": "p2"},
		"parseTxImagePrompt": "  custom image {NOW}  ",
		"parseTxTextPrompt": "   "
	}`
	chat, err := ResolveChatProvider(&cfgJSON)
	if err != nil {
		t.Fatal(err)
	}
	if chat.ProviderID != "p1" || chat.Model != "tm" || chat.APIKey != "sk-1" || chat.BaseURL != "https://example.com/v1" || chat.Name == nil || *chat.Name != "P1" {
		t.Fatalf("chat cfg = %+v", chat)
	}
	// p2 缺 visionModel → 报错。
	if _, err := ResolveVisionProvider(&cfgJSON); err == nil {
		t.Fatal("vision provider missing visionModel should error")
	} else {
		var nve *NoVisionProviderError
		if !errors.As(err, &nve) || nve.Message != "provider 'p2' visionModel empty" {
			t.Fatalf("vision error = %v", err)
		}
	}
	// 自定义 prompt：仅非空字符串生效，返回原始（不 strip）。
	imgPrompt := GetCustomPrompt(&cfgJSON, "parseTxImagePrompt")
	if imgPrompt == nil || *imgPrompt != "  custom image {NOW}  " {
		t.Fatalf("image custom prompt = %v", imgPrompt)
	}
	if got := GetCustomPrompt(&cfgJSON, "parseTxTextPrompt"); got != nil {
		t.Fatalf("whitespace prompt should be ignored: %q", *got)
	}
	if got := GetCustomPrompt(&cfgJSON, "missing"); got != nil {
		t.Fatal("missing prompt should be nil")
	}

	cases := []struct {
		name    string
		input   *string
		wantMsg string
		vision  bool
	}{
		{"nil profile", nil, "user has no ai_config (kind=text)", false},
		{"empty config", new(""), "user has no ai_config (kind=text)", false},
		{"invalid json", new("{bad"), "ai_config_json invalid JSON:", false},
		{"not dict", new("[]"), "ai_config not a dict", false},
		{"no binding", new(`{"providers":[]}`), "textProviderId not bound", false},
		{"no providers", new(`{"binding":{"textProviderId":"x"}}`), "provider 'x' not found", false},
		{"no apikey", new(`{"providers":[{"id":"x","baseUrl":"u","textModel":"m"}],"binding":{"textProviderId":"x"}}`), "provider 'x' apiKey empty", false},
		{"no baseurl", new(`{"providers":[{"id":"x","apiKey":"k","textModel":"m"}],"binding":{"textProviderId":"x"}}`), "provider 'x' baseUrl empty", false},
		{"no model", new(`{"providers":[{"id":"x","apiKey":"k","baseUrl":"u"}],"binding":{"textProviderId":"x"}}`), "provider 'x' textModel empty", false},
		{"vision unbound", new(`{"providers":[{"id":"x","apiKey":"k","baseUrl":"u","visionModel":"m"}],"binding":{}}`), "visionProviderId not bound", true},
		{"vision no model", new(`{"providers":[{"id":"x","apiKey":"k","baseUrl":"u","textModel":"m"}],"binding":{"visionProviderId":"x"}}`), "provider 'x' visionModel empty", true},
	}
	for _, tc := range cases {
		var err error
		if tc.vision {
			_, err = ResolveVisionProvider(tc.input)
		} else {
			_, err = ResolveChatProvider(tc.input)
		}
		if err == nil || !strings.HasPrefix(err.Error(), tc.wantMsg) {
			t.Fatalf("%s: err=%v want prefix %q", tc.name, err, tc.wantMsg)
		}
		if tc.vision {
			if _, ok := errors.AsType[*NoVisionProviderError](err); !ok {
				t.Fatalf("%s: expected NoVisionProviderError, got %T", tc.name, err)
			}
		} else {
			if _, ok := errors.AsType[*NoChatProviderError](err); !ok {
				t.Fatalf("%s: expected NoChatProviderError, got %T", tc.name, err)
			}
		}
	}
}

func TestTryParseJSON(t *testing.T) {
	if got := TryParseJSON(`{"a":1}`); got == nil {
		t.Fatal("direct dict failed")
	}
	if got := TryParseJSON(`[1, 2]`); got == nil {
		t.Fatal("direct list failed")
	}
	if got := TryParseJSON(`42`); got != nil {
		t.Fatalf("scalar should be rejected: %#v", got)
	}
	if got := TryParseJSON("说明\n```json\n{\"tx_drafts\": []}\n```\n尾注"); got == nil {
		t.Fatalf("code block failed")
	} else if _, ok := got.(*Object); !ok {
		t.Fatalf("code block type = %T", got)
	}
	if got := TryParseJSON("prefix {\"tx_drafts\": [{\"a\": 1}]} suffix"); got == nil {
		t.Fatal("greedy object fallback failed")
	}
	if got := TryParseJSON("not json at all"); got != nil {
		t.Fatalf("malformed = %#v", got)
	}
	if got := TryParseJSON(""); got != nil {
		t.Fatalf("empty = %#v", got)
	}
	// 键序保留。
	obj := TryParseJSON(`{"b": 1, "a": 2}`).(*Object)
	if strings.Join(obj.Keys, ",") != "b,a" {
		t.Fatalf("key order = %v", obj.Keys)
	}
}

func TestRejectedParam(t *testing.T) {
	if got := RejectedParam(NewObject().Set("temperature", 0.2).Set("model", "o1"), 400,
		`{"error":{"param":"temperature","message":"unsupported value"}}`); got != "temperature" {
		t.Fatalf("structured param = %q", got)
	}
	moonshot := `{"error":{"message":"invalid temperature: only 1 is allowed for this model","type":"invalid_request_error"}}`
	if got := RejectedParam(NewObject().Set("temperature", 0.2).Set("model", "kimi-k2.5"), 400, moonshot); got != "temperature" {
		t.Fatalf("moonshot fallback = %q", got)
	}
	if got := RejectedParam(NewObject().Set("model", "missing").Set("messages", []any{}), 404, `{"error":"model not found"}`); got != "" {
		t.Fatalf("required key stripped: %q", got)
	}
	if got := RejectedParam(NewObject().Set("temperature", 0.2).Set("model", "x"), 429, `{"error":"rate limited"}`); got != "" {
		t.Fatalf("non param error = %q", got)
	}
	if got := RejectedParam(NewObject().Set("temperature", 0.2), 200, ""); got != "" {
		t.Fatalf("success status = %q", got)
	}
	payload := NewObject().Set("model", "x").Set("messages", []any{}).Set("response_format", NewObject())
	if got := RejectedParam(payload, 400, `{"error":{"message":"response_format is not supported by this model"}}`); got != "response_format" {
		t.Fatalf("response_format = %q", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestClient(fn roundTripFunc) *http.Client { return &http.Client{Transport: fn} }

func TestCallChatJSONRetriesAndAdaptive(t *testing.T) {
	const cfgBase = "https://example.com/v1"
	cfg := &ChatProviderConfig{ProviderID: "p1", BaseURL: cfgBase, APIKey: "sk-secret", Model: "m1"}

	t.Run("parse fail then success", func(t *testing.T) {
		var mu sync.Mutex
		var payloads []map[string]any
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			_ = json.Unmarshal(raw, &obj)
			mu.Lock()
			payloads = append(payloads, obj)
			mu.Unlock()
			if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-secret" {
				t.Errorf("unexpected request %s %s", r.URL.Path, r.Header.Get("Authorization"))
			}
			content := "not json"
			if len(payloads) == 2 {
				content = "```json\n{\"tx_drafts\": []}\n```"
			}
			body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
		})
		res, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		obj, ok := res.(*Object)
		if !ok {
			t.Fatalf("result type = %T", res)
		}
		if arr, _ := obj.Get("tx_drafts"); arr == nil {
			t.Fatalf("result = %#v", obj)
		}
		if len(payloads) != 2 {
			t.Fatalf("attempts = %d", len(payloads))
		}
		if payloads[0]["temperature"] != 0.2 || payloads[0]["response_format"] == nil {
			t.Fatalf("attempt0 payload = %#v", payloads[0])
		}
		if payloads[1]["temperature"] != 0.05 {
			t.Fatalf("attempt1 payload = %#v", payloads[1])
		}
		if _, exists := payloads[1]["response_format"]; exists {
			t.Fatalf("attempt1 should drop response_format: %#v", payloads[1])
		}
	})

	t.Run("both parse fail returns JsonParseFailed", func(t *testing.T) {
		content := strings.Repeat("x", 200) + "not json"
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
		})
		_, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
		var jp *JSONParseFailedError
		if !errors.As(err, &jp) {
			t.Fatalf("err = %v (%T)", err, err)
		}
		if jp.RawContent != content || !strings.Contains(jp.Message, "attempt 2") || !strings.Contains(jp.Message, "raw[:120]=") {
			t.Fatalf("json parse error = %+v", jp)
		}
	})

	t.Run("temperature rejected then succeeds", func(t *testing.T) {
		moonshot := `{"error":{"message":"invalid temperature: only 1 is allowed for this model","type":"invalid_request_error"}}`
		var payloads []map[string]any
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			_ = json.Unmarshal(raw, &obj)
			payloads = append(payloads, obj)
			if _, has := obj["temperature"]; has {
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(moonshot)), Header: http.Header{}}, nil
			}
			body := `{"choices":[{"message":{"content":"{\"ok\": true}"}}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		res, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		if obj, ok := res.(*Object); !ok || obj.Keys[0] != "ok" {
			t.Fatalf("result = %#v", res)
		}
		if len(payloads) != 2 {
			t.Fatalf("requests = %d", len(payloads))
		}
		if _, has := payloads[0]["temperature"]; !has {
			t.Fatalf("first request missing temperature")
		}
		if _, has := payloads[1]["temperature"]; has {
			t.Fatalf("second request still has temperature")
		}
		if payloads[0]["response_format"] == nil || payloads[1]["response_format"] == nil {
			t.Fatalf("adaptive retry should keep response_format within attempt0")
		}
	})

	t.Run("non param error maps to ChatProviderError", func(t *testing.T) {
		body := strings.Repeat("b", 250)
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		_, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
		var cp *ChatProviderError
		if !errors.As(err, &cp) {
			t.Fatalf("err=%v (%T)", err, err)
		}
		if !strings.HasPrefix(cp.Error(), "provider p1 returned 400: ") || strings.Contains(cp.Error(), "sk-secret") {
			t.Fatalf("message = %q", cp.Error())
		}
		if len([]rune(strings.TrimPrefix(cp.Error(), "provider p1 returned 400: "))) != 200 {
			t.Fatalf("body truncation length = %d", len([]rune(strings.TrimPrefix(cp.Error(), "provider p1 returned 400: "))))
		}
	})

	t.Run("timeout retries then ChatProviderError", func(t *testing.T) {
		attempts := 0
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			attempts++
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		_, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}},
			ChatCallOptions{HTTPClient: client, Timeout: 20 * time.Millisecond})
		var cp *ChatProviderError
		if !errors.As(err, &cp) || !strings.Contains(cp.Error(), "timed out after") || !strings.HasPrefix(cp.Error(), "provider p1 timed out after") {
			t.Fatalf("err = %v", err)
		}
		if attempts != 2 {
			t.Fatalf("timeout attempts = %d", attempts)
		}
	})

	t.Run("network error no retry", func(t *testing.T) {
		attempts := 0
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			attempts++
			return nil, errors.New("connection refused")
		})
		_, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
		var cp *ChatProviderError
		if !errors.As(err, &cp) || !strings.HasPrefix(cp.Error(), "network error:") {
			t.Fatalf("err = %v", err)
		}
		if attempts != 1 {
			t.Fatalf("network attempts = %d", attempts)
		}
	})

	t.Run("invalid response is internal error not provider error", func(t *testing.T) {
		for name, body := range map[string]string{
			"invalid json":  "not-json",
			"empty choices": `{"choices":[]}`,
		} {
			client := newTestClient(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
			})
			_, err := CallChatJSON(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: client})
			if _, ok := errors.AsType[*InternalError](err); !ok {
				t.Fatalf("%s: expected InternalError, got %T %v", name, err, err)
			}
			if _, ok := errors.AsType[*ChatProviderError](err); ok {
				t.Fatalf("%s: should not be ChatProviderError", name)
			}
		}
	})
}

func TestPostChatAdaptiveMaxStrips(t *testing.T) {
	payload := NewObject().
		Set("model", "m").Set("messages", []any{}).
		Set("temperature", 0.2).Set("response_format", NewObject()).
		Set("top_p", 1).Set("seed", 42)
	var payloads []map[string]any
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		payloads = append(payloads, obj)
		// 依次点名下一个可选参数
		msg := "error"
		for _, key := range []string{"temperature", "response_format", "top_p", "seed"} {
			if _, has := obj[key]; has {
				msg = "bad " + key
				break
			}
		}
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(msg)), Header: http.Header{}}, nil
	})
	resp, err := PostChatAdaptive(context.Background(), client, "https://example.com/chat", map[string]string{}, payload, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 400 || len(payloads) != 4 {
		t.Fatalf("status=%d requests=%d", resp.StatusCode, len(payloads))
	}
	if _, has := payloads[3]["seed"]; !has {
		t.Fatalf("4th request should still have 4th optional key: %#v", payloads[3])
	}
	if payload.Has("temperature") != true {
		t.Fatal("caller payload must not be mutated")
	}
}

func TestStreamChatCompletion(t *testing.T) {
	cfg := &ChatProviderConfig{ProviderID: "p1", BaseURL: "https://example.com/v1", APIKey: "sk-stream", Model: "m1"}

	t.Run("parses sse frames and skips malformed", func(t *testing.T) {
		var got []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Accept") != "text/event-stream" {
				t.Errorf("request path=%s accept=%s", r.URL.Path, r.Header.Get("Accept"))
			}
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			_ = json.Unmarshal(raw, &obj)
			if obj["stream"] != true || obj["temperature"] != 0.3 || obj["model"] != "m1" {
				t.Errorf("stream payload = %#v", obj)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			frames := []string{
				": keepalive\n\n",
				"data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n",
				"data: {broken json\n\n",
				"data: {\"choices\":[]}\n\n",
				"data: {\"choices\":[{\"delta\":{}}]}\n\n",
				"data:{\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n",
				"data: [DONE]\n\n",
				"data: {\"choices\":[{\"delta\":{\"content\":\"忽略\"}}]}\n\n",
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, f)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer server.Close()
		cfg2 := *cfg
		cfg2.BaseURL = server.URL + "/v1"
		err := StreamChatCompletion(context.Background(), &cfg2, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: server.Client(), Timeout: 2 * time.Second}, func(s string) error {
			got = append(got, s)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, "") != "你好" {
			t.Fatalf("stream deltas = %v", got)
		}
	})

	t.Run("strips temperature and reopens stream", func(t *testing.T) {
		var payloads []map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			_ = json.Unmarshal(raw, &obj)
			payloads = append(payloads, obj)
			if _, has := obj["temperature"]; has {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid temperature: only 1 is allowed for this model"}}`)
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		}))
		defer server.Close()
		cfg2 := *cfg
		cfg2.BaseURL = server.URL
		var got []string
		err := StreamChatCompletion(context.Background(), &cfg2, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: server.Client(), Timeout: 2 * time.Second}, func(s string) error {
			got = append(got, s)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(payloads) != 2 || strings.Join(got, "") != "ok" {
			t.Fatalf("payloads=%d got=%v", len(payloads), got)
		}
		if _, has := payloads[1]["temperature"]; has {
			t.Fatalf("temperature not stripped: %#v", payloads[1])
		}
	})

	t.Run("http error body truncated", func(t *testing.T) {
		body := strings.Repeat("错", 250)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, body)
		}))
		defer server.Close()
		cfg2 := *cfg
		cfg2.BaseURL = server.URL
		err := StreamChatCompletion(context.Background(), &cfg2, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: server.Client(), Timeout: 2 * time.Second}, func(string) error { return nil })
		var cp *ChatProviderError
		if !errors.As(err, &cp) || !strings.HasPrefix(cp.Error(), "provider p1 returned 400: ") {
			t.Fatalf("err = %v", err)
		}
		if len([]rune(strings.TrimPrefix(cp.Error(), "provider p1 returned 400: "))) != 200 {
			t.Fatalf("truncated len = %d", len([]rune(strings.TrimPrefix(cp.Error(), "provider p1 returned 400: "))))
		}
	})

	t.Run("headers timeout becomes network error", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer server.Close()
		defer close(release)
		cfg2 := *cfg
		cfg2.BaseURL = server.URL
		err := StreamChatCompletion(context.Background(), &cfg2, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: server.Client(), Timeout: 30 * time.Millisecond}, func(string) error { return nil })
		var cp *ChatProviderError
		if !errors.As(err, &cp) || !strings.HasPrefix(cp.Error(), "network error:") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("mid-stream read error and yield error", func(t *testing.T) {
		client := newTestClient(func(r *http.Request) (*http.Response, error) {
			first := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n"
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(
				strings.NewReader(first), errReader{},
			))}, nil
		})
		var got []string
		err := StreamChatCompletion(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: client, Timeout: time.Second}, func(s string) error {
			got = append(got, s)
			return nil
		})
		var cp *ChatProviderError
		if !errors.As(err, &cp) || !strings.HasPrefix(cp.Error(), "network error:") {
			t.Fatalf("err = %v", err)
		}
		if len(got) != 1 || got[0] != "a" {
			t.Fatalf("got=%v", got)
		}
		// yield 返回错误原样上抛。
		sentinel := errors.New("client gone")
		client2 := newTestClient(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"))}, nil
		})
		err = StreamChatCompletion(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: client2, Timeout: time.Second}, func(string) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("yield error = %v", err)
		}
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestNormalizeDrafts(t *testing.T) {
	// 顶层非 dict。
	_, err := NormalizeDrafts([]any{})
	var se *SchemaInvalidError
	if !errors.As(err, &se) || se.Message != "expected JSON object with `tx_drafts` key, got list" {
		t.Fatalf("top-level err = %v", err)
	}
	if _, err := NormalizeDrafts(nil); !errors.As(err, &se) || se.Message != "expected JSON object with `tx_drafts` key, got NoneType" {
		t.Fatalf("nil err = %v", err)
	}
	// 缺 tx_drafts：保留键顺序取前 5 个。
	parsed, _ := ParseJSONValue(`{"f":1,"b":2,"e":3,"a":4,"d":5,"c":6}`)
	_, err = NormalizeDrafts(parsed)
	if !errors.As(err, &se) || se.Message != "`tx_drafts` missing or not array; top-level keys present: ['f', 'b', 'e', 'a', 'd']" {
		t.Fatalf("missing drafts err = %v", err)
	}
	parsed2, _ := ParseJSONValue(`{"tx_drafts": "nope", "x": 1}`)
	_, err = NormalizeDrafts(parsed2)
	if !errors.As(err, &se) || se.Message != "`tx_drafts` missing or not array; top-level keys present: ['tx_drafts', 'x']" {
		t.Fatalf("not array err = %v", err)
	}

	raw, _ := ParseJSONValue(`{
		"tx_drafts": [
			"not a dict",
			{"amount": "12", "type": "income"},
			{},
			{
				"type": "income",
				"amount": -45.5,
				"currency": "usd",
				"happened_at": "2026-05-06T12:30:00Z",
				"category_name": "  餐饮 ",
				"account_name": " 微信 ",
				"from_account_name": "  ",
				"to_account_name": " 招行 ",
				"note": " 星巴克 ",
				"tags": [" 商务 ", "", 3, "商务"],
				"confidence": "high"
			},
			{"amount": 10, "type": "weird", "currency": "美元", "confidence": "bogus"},
			{"amount": true, "tags": "ab", "happened_at": 123, "category_name": 0, "from_account_name": false}
		]
	}`)
	drafts, err := NormalizeDrafts(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 3 {
		t.Fatalf("drafts count = %d: %+v", len(drafts), drafts)
	}
	d := drafts[0]
	if d.Type != "income" || d.Amount != 45.5 || d.Currency != "USD" || d.CategoryName != "餐饮" || d.AccountName != "微信" ||
		d.FromAccountName != nil || d.ToAccountName == nil || *d.ToAccountName != "招行" || d.Note != "星巴克" ||
		len(d.Tags) != 2 || d.Tags[0] != " 商务 " || d.Confidence != "high" {
		t.Fatalf("draft0 = %+v", d)
	}
	if drafts[1].Type != "expense" || drafts[1].Amount != 10 || drafts[1].Currency != "" || drafts[1].Confidence != "medium" || drafts[1].HappenedAt != "" {
		t.Fatalf("draft1 = %+v", drafts[1])
	}
	// bool 是 Python int 子类：true→1.0；tags 字符串按字符迭代；happened_at 非字符串真值保留。
	if drafts[2].Amount != 1 || drafts[2].HappenedAt != int64(123) || drafts[2].CategoryName != "" || drafts[2].FromAccountName != nil {
		t.Fatalf("draft2 = %+v", drafts[2])
	}
	if len(drafts[2].Tags) != 2 || drafts[2].Tags[0] != "a" || drafts[2].Tags[1] != "b" {
		t.Fatalf("draft2 tags = %+v", drafts[2].Tags)
	}
	// 输出键序与 Python 浮点文本。
	encoded, err := json.Marshal(drafts[0])
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"type":"income","amount":45.5,"currency":"USD","happened_at":"2026-05-06T12:30:00Z","category_name":"餐饮","account_name":"微信","from_account_name":null,"to_account_name":"招行","note":"星巴克","tags":[" 商务 ","商务"],"confidence":"high"}`
	if string(encoded) != wantJSON {
		t.Fatalf("draft json =\n%s\nwant\n%s", encoded, wantJSON)
	}
	// 空 tags 输出 []。
	emptyEnc, _ := json.Marshal(drafts[1])
	if !strings.Contains(string(emptyEnc), `"tags":[]`) || !strings.Contains(string(emptyEnc), `"amount":10.0`) {
		t.Fatalf("draft1 json = %s", emptyEnc)
	}

	// 非字符串真值字段 / 不可哈希字段 → 上游未捕获异常（InternalError 而非 SchemaInvalid）。
	badCases := []string{
		`{"tx_drafts":[{"amount":1,"category_name":123}]}`,
		`{"tx_drafts":[{"amount":1,"note":"x","account_name":["a"]}]}`,
		`{"tx_drafts":[{"amount":1,"tags":123}]}`,
		`{"tx_drafts":[{"amount":1,"type":[]}]}`,
		`{"tx_drafts":[{"amount":1,"confidence":{}}]}`,
	}
	for _, c := range badCases {
		parsed, _ := ParseJSONValue(c)
		_, err := NormalizeDrafts(parsed)
		if _, ok := errors.AsType[*InternalError](err); !ok {
			t.Fatalf("%s: expected InternalError, got %T %v", c, err, err)
		}
		if strings.Contains(err.Error(), "schema") {
			t.Fatalf("%s: unexpected schema error %v", c, err)
		}
	}

	if got := NormCurrency("$"); got != "USD" {
		t.Fatalf("$ → %s", got)
	}
	if got := NormCurrency("  jpy  "); got != "JPY" {
		t.Fatalf("jpy → %s", got)
	}
	for _, raw := range []any{"美元", "¥", "US", "USDD", "U$D", "", nil, 123} {
		if got := NormCurrency(raw); got != "" {
			t.Fatalf("NormCurrency(%v)=%q", raw, got)
		}
	}
}

func TestEmbedQuery(t *testing.T) {
	ctx := context.Background()
	if _, err := EmbedQuery(ctx, EmbeddingConfig{APIKey: ""}, "q"); err == nil {
		t.Fatal("empty key should error")
	} else {
		var ue *EmbeddingUnavailableError
		if !errors.As(err, &ue) || ue.Message != EmbeddingUnavailableMessage {
			t.Fatalf("err = %v", err)
		}
	}
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer emb-key" {
			t.Errorf("request path=%s auth=%s", r.URL.Path, r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.1, 0.2, -0.5]}]}`)
	}))
	defer server.Close()
	vec, err := EmbedQuery(ctx, EmbeddingConfig{BaseURL: server.URL + "/v1", APIKey: "emb-key", Model: "fake-embed", HTTPClient: server.Client()}, "查询")
	if err != nil {
		t.Fatal(err)
	}
	if len(vec) != 3 || vec[0] != 0.1 || vec[1] != 0.2 || vec[2] != -0.5 {
		t.Fatalf("vec = %v", vec)
	}
	if captured["model"] != "fake-embed" || captured["input"] != "查询" {
		t.Fatalf("embed payload = %#v", captured)
	}

	// 非 2xx / 坏 shape / 网络错误 → InternalError（上游 500），且不泄露 key。
	for name, handler := range map[string]http.HandlerFunc{
		"status": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, "bad key emb-key")
		},
		"shape": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"embedding":"oops"}]}`)
		},
		"json":  func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `not json`) },
		"empty": func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) },
	} {
		s := httptest.NewServer(handler)
		_, err := EmbedQuery(ctx, EmbeddingConfig{BaseURL: s.URL, APIKey: "emb-key", Model: "m", HTTPClient: s.Client()}, "q")
		s.Close()
		if _, ok := errors.AsType[*InternalError](err); !ok {
			t.Fatalf("%s: expected InternalError, got %T %v", name, err, err)
		}
		if strings.Contains(err.Error(), "emb-key") {
			t.Fatalf("%s: key leaked in error %q", name, err.Error())
		}
	}
	// 超时 → InternalError。
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer hang.Close()
	_, err = EmbedQuery(ctx, EmbeddingConfig{BaseURL: hang.URL, APIKey: "emb-key", Model: "m", Timeout: 20 * time.Millisecond, HTTPClient: hang.Client()}, "q")
	if _, ok := errors.AsType[*InternalError](err); !ok {
		t.Fatalf("timeout expected InternalError, got %T %v", err, err)
	}
}
