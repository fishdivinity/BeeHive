package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPresetCatalogAndCompliance(t *testing.T) {
	if len(domesticPresetTemplates) != 6 || len(internationalPresetTemplates) != 5 || len(allPresetTemplates) != 11 {
		t.Fatalf("preset counts = %d/%d/%d", len(domesticPresetTemplates), len(internationalPresetTemplates), len(allPresetTemplates))
	}
	wantDomestic := []string{"deepseek", "aliyun_bailian", "siliconflow", "zhipu_glm", "kimi", "volcengine_ark"}
	for i, id := range wantDomestic {
		if domesticPresetTemplates[i].ID != id {
			t.Fatalf("domestic[%d] = %s want %s", i, domesticPresetTemplates[i].ID, id)
		}
	}
	if len(getVisiblePresetTemplates(true)) != 6 || len(getVisiblePresetTemplates(false)) != 11 {
		t.Fatal("visible preset counts mismatch")
	}
	for _, tc := range []struct{ url, wire string }{
		{"https://api.deepseek.com", wireStyleThinkingObject},
		{"https://dashscope.aliyuncs.com/compatible-mode/v1", wireStyleEnableThinkingBool},
		{"https://api.openai.com/v1", wireStyleReasoningEffort},
	} {
		provider := NewObject().Set("baseUrl", tc.url)
		if got := thinkingWireStyleFor(provider); got != tc.wire {
			t.Fatalf("%s wire = %s want %s", tc.url, got, tc.wire)
		}
	}
	if resolveTemplate("", "", "https://api.max.ai/v1") != nil {
		t.Fatal("api.max.ai must not match xaa preset")
	}

	if !isModelAllowed("gpt-4o", "", false) || isModelAllowed("gpt-4o", "", true) {
		t.Fatal("global vs domestic model policy mismatch")
	}
	if !isModelAllowed("qwen-plus", "Qwen Plus", true) || isModelAllowed("safe", "OpenAI Mirror", true) {
		t.Fatal("display-name compliance mismatch")
	}
	if isDisallowedEndpoint("https://api.openai.com/v1", false) || !isDisallowedEndpoint("https://api.openai.com/v1", true) {
		t.Fatal("endpoint compliance mismatch")
	}
	if isDisallowedEndpoint("https://api.max.ai/v1", true) {
		t.Fatal("x.ai suffix false positive")
	}
	openaiProvider := NewObject().Set("id", "openai").Set("baseUrl", "https://proxy.example.cn/v1")
	if isProviderUnavailable(openaiProvider, false) || !isProviderUnavailable(openaiProvider, true) {
		t.Fatal("provider compliance mismatch")
	}
	if !isProviderUnavailable(NewObject().Set("id", "p1").Set("baseUrl", "https://x.cn").Set("savedModels", []any{NewObject().Set("id", "gpt-4.1-mini")}), true) {
		t.Fatal("savedModels compliance mismatch")
	}
	sanitized := sanitizeErrorMessage("OpenAI failed via api.openai.com; gpt-4o and x.ai", true)
	if strings.Contains(strings.ToLower(sanitized), "openai") || strings.Contains(strings.ToLower(sanitized), "gpt-4o") || strings.Contains(sanitized, "x.ai") {
		t.Fatalf("sanitized = %q", sanitized)
	}
}

func TestThinkingControlAndModelNormalization(t *testing.T) {
	if ctrl, _ := InferThinkingControl(nil, "deepseek-reasoner"); ctrl != thinkingControlFixedOn {
		t.Fatalf("reasoner ctrl = %q", ctrl)
	}
	if ctrl, efforts := InferThinkingControl(nil, "o3-mini"); ctrl != thinkingControlEffortLevels || !reflect.DeepEqual(efforts, []string{"low", "high"}) {
		t.Fatalf("o3 ctrl = %q %v", ctrl, efforts)
	}
	if ctrl, _ := InferThinkingControl(nil, "Qwen/Qwen3-8B"); ctrl != thinkingControlToggle {
		t.Fatalf("qwen3 ctrl = %q", ctrl)
	}
	saved := NewObject().Set("id", "custom-model").Set("thinkingControl", "unsupported")
	provider := NewObject().Set("savedModels", []any{saved})
	if ctrl, _ := InferThinkingControl(provider, "custom-model"); ctrl != thinkingControlUnsupported {
		t.Fatalf("saved ctrl = %q", ctrl)
	}
	params := BuildThinkingParams(ThinkingParamsOptions{
		Provider: NewObject().Set("id", "ds").Set("templateId", "deepseek").Set("baseUrl", "https://api.deepseek.com"),
		ModelID:  "deepseek-chat", Mode: "on", Effort: "high", ThinkingControl: thinkingControlEffortLevels,
	})
	if !reflect.DeepEqual(params, map[string]any{
		"thinking": map[string]any{"type": "enabled"}, "reasoning_effort": "high",
	}) {
		t.Fatalf("thinkingObject params = %#v", params)
	}
	if got := BuildThinkingParams(ThinkingParamsOptions{Mode: "followModel"}); got != nil {
		t.Fatalf("followModel params = %#v", got)
	}
	if got := BuildThinkingParams(ThinkingParamsOptions{Mode: "off", ThinkingControl: thinkingControlToggle, ThinkingWireStyle: wireStyleEnableThinkingBool}); !reflect.DeepEqual(got, map[string]any{"enable_thinking": false}) {
		t.Fatalf("enableThinking params = %#v", got)
	}

	raw := NewObject().
		Set("id", "qwen3-32b").Set("display_name", "Qwen3 32B").
		Set("capabilities", NewObject().Set("tools", true)).
		Set("thinking_efforts", []any{"low", "high"})
	got := NormalizeDiscoveredModel(raw, "aliyun_bailian", "https://dashscope.aliyuncs.com/compatible-mode/v1", false)
	want := map[string]any{
		"id": "qwen3-32b", "displayName": "Qwen3 32B",
		"capabilities": []string{"text", "chatTools", "thinking"}, "thinkingControl": "effortLevels",
		"supportedEfforts": []string{"low", "high"}, "verified": false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized = %#v want %#v", got, want)
	}
	if NormalizeDiscoveredModel("text-embedding-3-small", "", "https://x.cn", false) != nil {
		t.Fatal("embedding model should be filtered")
	}
	if NormalizeDiscoveredModel("gpt-4o", "", "https://x.cn", true) != nil {
		t.Fatal("domestic-disallowed model should be filtered")
	}
}

func TestFourSceneProviderResolution(t *testing.T) {
	cfg := `{
		"providers": [
			{"id":"ds","name":"DeepSeek","templateId":"deepseek","apiKey":"sk-ds","baseUrl":"https://api.deepseek.com","textModel":"deepseek-chat","savedModels":[{"id":"deepseek-chat","displayName":"DeepSeek Chat","capabilities":["text","chatTools","thinking"],"thinkingControl":"effortLevels","supportedEfforts":["low","high"]}]},
			{"id":"sf","name":"硅基流动","templateId":"siliconflow","apiKey":"sk-sf","baseUrl":"https://api.siliconflow.cn/v1","savedModels":[{"id":"Qwen/Qwen3-8B","capabilities":["text","chatTools","thinking"]},{"id":"Qwen/Qwen2.5-VL-7B-Instruct","capabilities":["vision"]},{"id":"FunAudioLLM/SenseVoiceSmall","capabilities":["speech"]}]}
		],
		"binding":{"chatProviderId":"ds","chatModelId":"deepseek-chat","textProviderId":"sf","textModelId":"Qwen/Qwen3-8B","visionProviderId":"sf","visionModelId":"Qwen/Qwen2.5-VL-7B-Instruct","speechProviderId":"sf"},
		"thinking":{"thinkingMode":"on","thinkingEffort":"low","bookkeepingThinkingMode":"off"}
	}`
	chat, err := ResolveChatProvider(&cfg)
	if err != nil || chat.ProviderID != "ds" || chat.Model != "deepseek-chat" || chat.ThinkingMode != "on" ||
		chat.ThinkingEffort != "low" || chat.ThinkingControl != thinkingControlEffortLevels || chat.ThinkingWireStyle != wireStyleThinkingObject {
		t.Fatalf("chat = %+v err=%v", chat, err)
	}
	text, err := ResolveTextProvider(&cfg)
	if err != nil || text.ProviderID != "sf" || text.Model != "Qwen/Qwen3-8B" || text.ThinkingMode != "off" {
		t.Fatalf("text = %+v err=%v", text, err)
	}
	vision, err := ResolveVisionProvider(&cfg)
	if err != nil || vision.ProviderID != "sf" || vision.Model != "Qwen/Qwen2.5-VL-7B-Instruct" || vision.ThinkingMode != "off" {
		t.Fatalf("vision = %+v err=%v", vision, err)
	}
	speech, err := ResolveSpeechProvider(&cfg)
	if err != nil || speech.ProviderID != "sf" || speech.Model != "FunAudioLLM/SenseVoiceSmall" {
		t.Fatalf("speech = %+v err=%v", speech, err)
	}

	fallback := `{"providers":[{"id":"sf","apiKey":"sk-sf","baseUrl":"https://api.siliconflow.cn/v1","savedModels":[{"id":"Qwen/Qwen3-8B","capabilities":["text"]}]}],"binding":{"textProviderId":"sf","textModelId":"Qwen/Qwen3-8B"}}`
	fb, err := ResolveChatProvider(&fallback)
	if err != nil || fb.ProviderID != "sf" || fb.Model != "Qwen/Qwen3-8B" || fb.ThinkingMode != thinkingDefaultModeFollow || fb.ThinkingEffort != thinkingDefaultEffort {
		t.Fatalf("fallback chat = %+v err=%v", fb, err)
	}

	onDevice := `{"providers":[{"id":"beecount_on_device","protocol":"onDevice","apiKey":"","baseUrl":"","textModel":"local-qwen"}],"binding":{"chatProviderId":"beecount_on_device"}}`
	if _, err := ResolveChatProvider(&onDevice); err == nil {
		t.Fatal("on-device chat must be rejected on cloud")
	}
	international := `{"providers":[{"id":"openai","templateId":"openai","apiKey":"sk-x","baseUrl":"https://api.openai.com/v1","textModel":"gpt-4o-mini"}],"binding":{"textProviderId":"openai"}}`
	if _, err := ResolveTextProvider(&international); err != nil {
		t.Fatalf("default international provider must be allowed: %v", err)
	}
	if _, err := ResolveTextProvider(&international, true); err == nil {
		t.Fatal("domestic-only must reject international provider")
	}
}

func TestValidateProviderBaseURL(t *testing.T) {
	for _, good := range []string{
		"http://127.0.0.1:11434/v1", "http://localhost:8080/v1", "http://[::1]:11434/v1",
		"http://192.168.1.50:8000/v1", "http://10.0.0.8:8000/v1", "http://172.16.0.9:8000/v1",
	} {
		if ok, msg := ValidateProviderBaseURL(context.Background(), good); !ok {
			t.Fatalf("%s should be allowed: %s", good, msg)
		}
	}
	for _, bad := range []string{
		"", "ftp://example.com/v1", "https://example.com/v1?x=1", "https://example.com/v1?",
		"https://example.com/v1#frag", "https://example.com/v1;param=1", "https://user:pass@example.com/v1",
		"https://@example.com/v1", "http://169.254.169.254/latest/meta-data", "http://169.254.0.1/v1",
		"http://100.100.100.200/latest/meta-data", "http://[fd00:ec2::254]/latest/meta-data",
		"http://[fe80::1]/v1", "http://0.0.0.0:8000/v1", "http://[::]:8000/v1",
		"http://[::ffff:169.254.169.254]/v1", "http://metadata.google.internal/computeMetadata/v1",
	} {
		if ok, _ := ValidateProviderBaseURL(context.Background(), bad); ok {
			t.Fatalf("%s should be rejected", bad)
		}
	}
}

func discoverTestService(t *testing.T, client *http.Client, limiter *RateLimiter, domestic bool) *Service {
	t.Helper()
	return New(Options{
		HTTPClient:          client,
		AIDomesticOnly:      domestic,
		DiscoverRateLimiter: limiter,
		Clock:               time.Now,
	})
}

func TestDiscoverModelsPolicy(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-x" {
			t.Errorf("unexpected request %s %s auth=%s", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		if r.URL.Query().Get("after") == "page1" {
			_, _ = io.WriteString(w, `{"models":["deepseek-chat"]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"qwen-plus","display_name":"Qwen Plus","capabilities":{"tools":true},"thinking_efforts":["low","high"]},{"id":"text-embedding-3-small"}],"has_more":true,"last_id":"page1"}`)
	}))
	defer server.Close()
	svc := discoverTestService(t, server.Client(), nil, false)
	resp, apiErr := svc.DiscoverModels(ctx, "u1", DiscoverModelsRequest{BaseURL: server.URL + "/v1", APIKey: "sk-x"})
	if apiErr != nil || resp == nil || !resp.Success || len(resp.Models) != 2 {
		t.Fatalf("discover resp = %+v err=%+v", resp, apiErr)
	}
	if resp.Models[0]["id"] != "deepseek-chat" || resp.Models[1]["id"] != "qwen-plus" {
		t.Fatalf("models = %#v", resp.Models)
	}
	if !reflect.DeepEqual(resp.Models[1]["capabilities"], []string{"text", "chatTools", "thinking"}) ||
		resp.Models[1]["thinkingControl"] != thinkingControlEffortLevels {
		t.Fatalf("normalized model = %#v", resp.Models[1])
	}
	if resp.ListSupported != true {
		t.Fatal("list_supported should be true")
	}

	missing, apiErr := svc.DiscoverModels(ctx, "u2", DiscoverModelsRequest{BaseURL: server.URL, APIKey: ""})
	if apiErr != nil || missing.ErrorCode == nil || *missing.ErrorCode != "AI_DISCOVER_MISSING_FIELDS" {
		t.Fatalf("missing fields = %+v err=%+v", missing, apiErr)
	}
	blocked, apiErr := discoverTestService(t, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("domestic-blocked request must not reach network")
		return nil, nil
	})}, nil, true).DiscoverModels(ctx, "u3", DiscoverModelsRequest{BaseURL: "https://api.openai.com/v1", APIKey: "sk-x"})
	if apiErr != nil || blocked.ErrorCode == nil || *blocked.ErrorCode != "AI_DISCOVER_PROVIDER_UNAVAILABLE" {
		t.Fatalf("domestic block = %+v err=%+v", blocked, apiErr)
	}
	invalidURL, apiErr := discoverTestService(t, server.Client(), nil, false).DiscoverModels(ctx, "u4", DiscoverModelsRequest{BaseURL: "http://169.254.169.254/v1", APIKey: "sk-x"})
	if apiErr != nil || invalidURL.ErrorCode == nil || *invalidURL.ErrorCode != "AI_DISCOVER_NETWORK" {
		t.Fatalf("invalid URL = %+v err=%+v", invalidURL, apiErr)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"OpenAI gpt-4o rejected via api.openai.com"}`)
	}))
	defer errServer.Close()
	upErr, _ := discoverTestService(t, errServer.Client(), nil, true).DiscoverModels(ctx, "u5", DiscoverModelsRequest{BaseURL: errServer.URL + "/v1", APIKey: "sk-x"})
	if upErr.ErrorCode == nil || *upErr.ErrorCode != "AI_DISCOVER_AUTH" || upErr.ListSupported != true ||
		upErr.ErrorMessage == nil || strings.Contains(strings.ToLower(*upErr.ErrorMessage), "openai") ||
		strings.Contains(strings.ToLower(*upErr.ErrorMessage), "gpt-4o") {
		t.Fatalf("upstream error = %+v", upErr)
	}

	now := time.Now()
	limiter := NewRateLimiter(60*time.Second, 30, func() time.Time { return now })
	rlSvc := discoverTestService(t, server.Client(), limiter, false)
	for i := 0; i < 30; i++ {
		if _, apiErr := rlSvc.DiscoverModels(ctx, "rate", DiscoverModelsRequest{}); apiErr != nil {
			t.Fatalf("call %d apiErr=%+v", i, apiErr)
		}
	}
	if _, apiErr := rlSvc.DiscoverModels(ctx, "rate", DiscoverModelsRequest{}); apiErr == nil || apiErr.Status != http.StatusTooManyRequests || apiErr.Extra["error_code"] != "AI_DISCOVER_RATE_LIMITED" {
		t.Fatalf("31st call = %+v", apiErr)
	}
}

func TestTestProviderNewShapesAndThinking(t *testing.T) {
	ctx := context.Background()
	var payloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		payloads = append(payloads, obj)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"reasoning_content":"ok-preview"}}]}`)
	}))
	defer server.Close()
	svc := New(Options{HTTPClient: server.Client(), Clock: time.Now})
	provider := TestProviderProvider{
		APIKey: "sk-test", BaseURL: server.URL, TextModel: "deepseek-chat",
		TemplateID: strPtr("deepseek"),
	}
	res, apiErr := svc.TestProvider(ctx, "u1", &TestProviderRequest{Provider: provider, Capability: "chat"})
	if apiErr != nil || res == nil || !res.Success || res.Preview != "ok-preview" {
		t.Fatalf("chat test = %+v err=%+v", res, apiErr)
	}
	if len(payloads) != 1 || payloads[0]["model"] != "deepseek-chat" {
		t.Fatalf("payload = %#v", payloads)
	}
	if thinking, ok := payloads[0]["thinking"].(map[string]any); !ok || thinking["type"] != "disabled" {
		t.Fatalf("cheap probe should disable thinking: %#v", payloads[0])
	}

	explicit := "explicit-model"
	res, apiErr = svc.TestProvider(ctx, "u2", &TestProviderRequest{
		Provider: TestProviderProvider{APIKey: "sk", BaseURL: server.URL, TextModel: "tm"}, Capability: "text", Model: explicit,
	})
	if apiErr != nil || res == nil || !res.Success || payloads[len(payloads)-1]["model"] != explicit {
		t.Fatalf("explicit model test = %+v err=%+v", res, apiErr)
	}
	savedProvider := TestProviderProvider{
		APIKey: "sk", BaseURL: server.URL,
		SavedModels: []map[string]any{{"id": "saved-model", "capabilities": []string{"text"}}},
	}
	res, apiErr = svc.TestProvider(ctx, "u2b", &TestProviderRequest{Provider: savedProvider, Capability: "chat"})
	if apiErr != nil || res == nil || !res.Success || payloads[len(payloads)-1]["model"] != "saved-model" {
		t.Fatalf("saved model test = %+v err=%+v", res, apiErr)
	}

	blockedSvc := New(Options{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("domestic-blocked test-provider must not call upstream")
		return nil, errors.New("unexpected network")
	})}, AIDomesticOnly: true, Clock: time.Now})
	blocked, apiErr := blockedSvc.TestProvider(ctx, "u3", &TestProviderRequest{
		Provider:   TestProviderProvider{ID: strPtr("openai"), APIKey: "sk", BaseURL: "https://proxy.example.cn/v1", TextModel: "gpt-4o"},
		Capability: "text",
	})
	if apiErr != nil || blocked.Success || blocked.ErrorCode == nil || *blocked.ErrorCode != "AI_TEST_PROVIDER_UNAVAILABLE" {
		t.Fatalf("blocked test-provider = %+v err=%+v", blocked, apiErr)
	}
}

func TestThinkingParamsReachProviderRequests(t *testing.T) {
	ctx := context.Background()
	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		captured = append(captured, obj)
		if obj["stream"] == true {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"ok\": true}"}}]}`)
	}))
	defer server.Close()
	cfg := &ChatProviderConfig{
		ProviderID: "ds", BaseURL: server.URL, APIKey: "sk", Model: "deepseek-chat",
		ThinkingWireStyle: wireStyleThinkingObject, ThinkingControl: thinkingControlToggle,
		ThinkingMode: "on", ThinkingEffort: "high", IsKnownPreset: true,
	}
	if _, err := CallChatJSON(ctx, cfg, []ChatMessage{{Role: "user", Content: "hi"}}, ChatCallOptions{HTTPClient: server.Client()}); err != nil {
		t.Fatal(err)
	}
	if thinking, ok := captured[0]["thinking"].(map[string]any); !ok || thinking["type"] != "enabled" {
		t.Fatalf("chat payload = %#v", captured[0])
	}
	streamCfg := *cfg
	streamCfg.ThinkingMode = "followModel"
	streamCfg.ThinkingWireStyle = wireStyleReasoningEffort
	streamCfg.ThinkingControl = thinkingControlEffortLevels
	err := StreamChatCompletion(ctx, &streamCfg, []ChatMessage{{Role: "user", Content: "hi"}},
		StreamOptions{HTTPClient: server.Client(), ThinkingMode: strPtr("on"), ThinkingEffort: strPtr("low")},
		func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if captured[1]["reasoning_effort"] != "low" {
		t.Fatalf("stream payload = %#v", captured[1])
	}
}
