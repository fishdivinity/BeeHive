package routers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/ai"
)

func TestDiscoverModelsHTTP(t *testing.T) {
	var seenAuth string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"qwen-plus","display_name":"Qwen Plus","capabilities":{"tools":true}}]}`)
	}))
	defer fake.Close()
	env := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.HTTPClient = fake.Client()
	}})
	token, _ := env.register("ai-discover-models@example.com", "web")
	body, _ := json.Marshal(map[string]any{"baseUrl": fake.URL + "/v1", "apiKey": "sk-discover"})
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/discover-models", token, body, "application/json", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("discover status=%d body=%s", resp.status, resp.body)
	}
	got := parseJSONMap(t, resp.body)
	if got["success"] != true || got["list_supported"] != true {
		t.Fatalf("discover body = %v", got)
	}
	models, _ := got["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("models = %v", got["models"])
	}
	model := models[0].(map[string]any)
	if model["id"] != "qwen-plus" || model["thinkingControl"] == nil {
		t.Fatalf("model = %v", model)
	}
	if seenAuth != "Bearer sk-discover" {
		t.Fatalf("authorization = %q", seenAuth)
	}
}

func TestTestProviderNewShapeAndAskValidationHTTP(t *testing.T) {
	var captured map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi there"}}]}`)
	}))
	defer fake.Close()
	env := newAITestEnv(t, aiTestEnvOptions{mutateAI: func(o *ai.Options) {
		o.HTTPClient = fake.Client()
	}})
	token, _ := env.register("ai-provider-check@example.com", "web")
	body, _ := json.Marshal(map[string]any{
		"provider": map[string]any{
			"apiKey": "sk-x", "baseUrl": fake.URL + "/v1", "textModel": "saved-model",
			"templateId": "deepseek", "savedModels": []any{map[string]any{"id": "saved-model", "capabilities": []string{"text"}}},
		},
		"capability": "chat", "model": "explicit-model",
	})
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/test-provider", token, body, "application/json", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("test-provider status=%d body=%s", resp.status, resp.body)
	}
	got := parseJSONMap(t, resp.body)
	if got["success"] != true || got["preview"] != "hi there" {
		t.Fatalf("test-provider body = %v", got)
	}
	if captured["model"] != "explicit-model" {
		t.Fatalf("provider model = %v", captured["model"])
	}

	bad, _ := json.Marshal(map[string]any{"query": "hello", "thinking_mode": "invalid"})
	badResp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, bad, "application/json", nil)
	if badResp.status != http.StatusUnprocessableEntity || !strings.Contains(string(badResp.body), "thinking_mode") {
		t.Fatalf("invalid thinking_mode = %d %s", badResp.status, badResp.body)
	}
}

func TestAskThinkingOverrideHTTP(t *testing.T) {
	fake := newFakeAIServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/embeddings":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"embedding": []float64{1, 0}}}})
		case "/chat/completions":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if stream, _ := payload["stream"].(bool); stream {
				writeChatStream(w, []string{"ok"})
				return
			}
			writeChatContent(w, `{"tx_drafts":[]}`)
		default:
			http.NotFound(w, r)
		}
	})
	env := newAITestEnv(t, aiTestEnvOptions{embeddingBaseURL: fake.URL, embeddingKey: "emb-key"})
	token, userID := env.register("ai-ask-thinking@example.com", "web")
	env.setAIConfig(userID, map[string]any{
		"binding": map[string]any{"chatProviderId": "p1", "textProviderId": "p1"},
		"providers": []any{map[string]any{
			"id": "p1", "apiKey": "pk", "baseUrl": fake.URL,
			"textModel": "deepseek-chat", "templateId": "deepseek",
		}},
	})
	body := []byte(`{"query":"编辑交易","thinking_mode":"on","thinking_effort":"low"}`)
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/ask", token, body, "application/json", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("ask status=%d body=%s", resp.status, resp.body)
	}
	frames := parseDataSSE(t, resp.body)
	if len(frames) == 0 || frames[0]["type"] != "chunk" {
		t.Fatalf("ask frames = %v", frames)
	}
	reqs := fake.requests("/chat/completions")
	if len(reqs) != 1 {
		t.Fatalf("chat requests = %d", len(reqs))
	}
	var payload map[string]any
	_ = json.Unmarshal(reqs[0].Body, &payload)
	thinking, ok := payload["thinking"].(map[string]any)
	if !ok || thinking["type"] != "enabled" {
		t.Fatalf("ask thinking payload = %#v", payload)
	}
}
