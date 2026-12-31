package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

// TestProviderProvider 对齐 TestProviderProvider（camelCase 字段）。
type TestProviderProvider struct {
	ID          *string          `json:"id"`
	Name        *string          `json:"name"`
	IsBuiltIn   bool             `json:"isBuiltIn"`
	APIKey      string           `json:"apiKey"`
	BaseURL     string           `json:"baseUrl"`
	TextModel   string           `json:"textModel"`
	VisionModel string           `json:"visionModel"`
	AudioModel  string           `json:"audioModel"`
	TemplateID  *string          `json:"templateId"`
	Protocol    *string          `json:"protocol"`
	SavedModels []map[string]any `json:"savedModels"`
}

// TestProviderRequest 对齐 TestProviderRequest。
type TestProviderRequest struct {
	Provider   TestProviderProvider `json:"provider"`
	Capability string               `json:"capability"`
	Model      string               `json:"model"`
}

// TestProviderResponse 对齐 TestProviderResponse（可空字段输出 null）。
type TestProviderResponse struct {
	Success      bool    `json:"success"`
	ErrorCode    *string `json:"error_code"`
	ErrorMessage *string `json:"error_message"`
	LatencyMs    int     `json:"latency_ms"`
	Preview      string  `json:"preview"`
}

// DecodeTestProviderRequest 解析并做基础形状校验（camelCase、多余字段忽略）。
// 422 校验明细由路由层组装；这里返回缺字段/类型错误。
func DecodeTestProviderRequest(data []byte) (*TestProviderRequest, error) {
	parsed, err := ParseJSONValue(string(data))
	if err != nil {
		return nil, err
	}
	obj, ok := parsed.(*Object)
	if !ok {
		return nil, errors.New("request body must be a JSON object")
	}
	rawProvider, exists := obj.Get("provider")
	if !exists {
		return nil, errors.New("provider is required")
	}
	if _, ok := rawProvider.(*Object); !ok {
		return nil, errors.New("provider must be an object")
	}
	rawCap, ok := obj.Get("capability")
	if !ok {
		return nil, errors.New("capability is required")
	}
	capStr, ok := rawCap.(string)
	if !ok || (capStr != "chat" && capStr != "text" && capStr != "vision" && capStr != "speech") {
		return nil, errors.New("capability must be chat, text, vision or speech")
	}
	var req TestProviderRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

// RateLimiter 是单 user 固定窗口限流（60s 内最多 30 次）。
type RateLimiter struct {
	mu      sync.Mutex
	windows map[string][]time.Time
	window  time.Duration
	max     int
	now     func() time.Time
}

// NewRateLimiter 构造限流器；now 可注入测试时钟（默认 time.Now）。
func NewRateLimiter(window time.Duration, max int, now func() time.Time) *RateLimiter {
	if window <= 0 {
		window = 60 * time.Second
	}
	if max <= 0 {
		max = 30
	}
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{windows: map[string][]time.Time{}, window: window, max: max, now: now}
}

// Allow 对齐 _check_rate_limit：先出队窗口外（严格大于 window），满额拒绝且不记时间戳。
func (l *RateLimiter) Allow(userID string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	window := l.windows[userID]
	cut := 0
	for cut < len(window) && now.Sub(window[cut]) > l.window {
		cut++
	}
	if cut > 0 {
		window = append([]time.Time(nil), window[cut:]...)
	}
	if len(window) >= l.max {
		l.windows[userID] = window
		return false
	}
	window = append(window, now)
	l.windows[userID] = window
	return true
}

// Reset 清空所有窗口（测试用）。
func (l *RateLimiter) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.windows = map[string][]time.Time{}
	l.mu.Unlock()
}

type testUpstreamHTTPError struct {
	StatusCode int
	Body       string
}

func (e *testUpstreamHTTPError) Error() string {
	return fmt.Sprintf("upstream %d: %s", e.StatusCode, truncRunes(e.Body, 120))
}

type testTimeoutError struct{ err error }

func (e *testTimeoutError) Error() string { return e.err.Error() }
func (e *testTimeoutError) Unwrap() error { return e.err }

type testNetworkError struct{ err error }

func (e *testNetworkError) Error() string { return e.err.Error() }
func (e *testNetworkError) Unwrap() error { return e.err }

// ClassifyTestProviderError 对齐 test_provider._classify_error。
func ClassifyTestProviderError(statusCode int, body string) string {
	if statusCode == 401 || statusCode == 403 {
		return "AI_TEST_AUTH"
	}
	if statusCode == 429 {
		return "AI_TEST_RATE_LIMITED"
	}
	bodyLower := strings.ToLower(body)
	if statusCode == 404 {
		return "AI_TEST_MODEL_NOT_FOUND"
	}
	if statusCode == 400 || statusCode == 422 {
		if strings.Contains(bodyLower, "temperature") {
			return "AI_TEST_UNKNOWN"
		}
		if strings.Contains(bodyLower, "model") &&
			(strings.Contains(bodyLower, "not") || strings.Contains(bodyLower, "invalid") || strings.Contains(bodyLower, "support")) {
			return "AI_TEST_MODEL_NOT_FOUND"
		}
		return "AI_TEST_UNKNOWN"
	}
	return "AI_TEST_UNKNOWN"
}

// TestCapabilityHTTPOptions 是三个 capability 探测的可注入选项。
type TestCapabilityHTTPOptions struct {
	HTTPClient *http.Client
	Timeout    time.Duration
}

func classifyProbeError(err error) error {
	if err == nil {
		return nil
	}
	if isTimeoutError(err) {
		return &testTimeoutError{err: err}
	}
	if _, ok := errors.AsType[*transportNetworkError](err); ok {
		return &testNetworkError{err: err}
	}
	if _, ok := errors.AsType[*transportTimeoutError](err); ok {
		return &testTimeoutError{err: err}
	}
	return err
}

func probeChatResponse(resp *HTTPResult) (string, error) {
	if resp.StatusCode >= 400 {
		return "", &testUpstreamHTTPError{StatusCode: resp.StatusCode, Body: resp.Text()}
	}
	parsed, err := ParseJSONValue(resp.Text())
	if err != nil {
		return "", err
	}
	obj, ok := parsed.(*Object)
	if !ok {
		return "", &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'get'", pythonTypeName(parsed))}
	}
	var message *Object
	if rawChoices, exists := obj.Get("choices"); exists {
		choices, ok := rawChoices.([]any)
		if !ok || len(choices) == 0 {
			return "", &InternalError{Message: "chat response has no choices"}
		}
		first, ok := asObject(choices[0])
		if !ok {
			return "", &InternalError{Message: "chat response choice is not an object"}
		}
		if rawMsg, exists := first.Get("message"); exists && rawMsg != nil {
			msg, ok := asObject(rawMsg)
			if !ok {
				return "", &InternalError{Message: "chat response message is not an object"}
			}
			message = msg
		} else {
			message = NewObject()
		}
	}
	if message == nil {
		return "", nil
	}
	rawContent, exists := message.Get("content")
	if !exists || rawContent == nil || rawContent == "" {
		if rawReasoning, has := message.Get("reasoning_content"); has {
			rawContent = rawReasoning
		}
	}
	if rawContent == nil || rawContent == "" {
		return "", nil
	}
	if s, ok := rawContent.(string); ok {
		return strings.TrimSpace(s), nil
	}
	if !truthy(rawContent) {
		return "", nil
	}
	return "", &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'strip'", pythonTypeName(rawContent))}
}

// TestTextCapability 对齐 _test_text：POST {base}/chat/completions，"hi"，adaptive 摘参。
func TestTextCapability(ctx context.Context, opts TestCapabilityHTTPOptions, baseURL, apiKey, model string, providerDict ...*Object) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	url := baseURL + "/chat/completions"
	payload := NewObject()
	payload.Set("model", model)
	payload.Set("messages", []any{NewObject().Set("role", "user").Set("content", "hi")})
	payload.Set("max_tokens", 16)
	payload.Set("temperature", 0.2)
	if len(providerDict) > 0 && providerDict[0] != nil {
		control, _ := InferThinkingControl(providerDict[0], model)
		if control == thinkingControlToggle || control == thinkingControlEffortLevels {
			for k, v := range BuildThinkingParams(ThinkingParamsOptions{
				Provider: providerDict[0], ModelID: model, Mode: "off",
			}) {
				payload.Set(k, v)
			}
		}
	}
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Content-Type":  "application/json",
	}
	resp, err := PostChatAdaptive(ctx, opts.HTTPClient, url, headers, payload, timeout)
	if err != nil {
		return "", classifyProbeError(err)
	}
	return probeChatResponse(resp)
}

// aiObject 把请求 DTO 转为 presets 使用的有序对象；字段名保持上游 camelCase。
func (p TestProviderProvider) aiObject() *Object {
	obj := NewObject()
	if p.ID != nil {
		obj.Set("id", *p.ID)
	}
	if p.Name != nil {
		obj.Set("name", *p.Name)
	}
	obj.Set("isBuiltIn", p.IsBuiltIn)
	obj.Set("apiKey", p.APIKey)
	obj.Set("baseUrl", p.BaseURL)
	obj.Set("textModel", p.TextModel)
	obj.Set("visionModel", p.VisionModel)
	obj.Set("audioModel", p.AudioModel)
	if p.TemplateID != nil {
		obj.Set("templateId", *p.TemplateID)
	}
	if p.Protocol != nil {
		obj.Set("protocol", *p.Protocol)
	}
	if p.SavedModels != nil {
		list := make([]any, 0, len(p.SavedModels))
		for _, item := range p.SavedModels {
			list = append(list, toAIValue(item))
		}
		obj.Set("savedModels", list)
	}
	return obj
}

// TestVisionCapability 对齐 _test_vision：发送上游红色 64x64 JPEG 样本 + "describe"。
func TestVisionCapability(ctx context.Context, opts TestCapabilityHTTPOptions, baseURL, apiKey, model string) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	url := baseURL + "/chat/completions"
	content := []any{
		NewObject().Set("type", "text").Set("text", "describe"),
		NewObject().Set("type", "image_url").Set("image_url", NewObject().Set("url", TEST_JPEG_DATA_URL)),
	}
	payload := NewObject()
	payload.Set("model", model)
	payload.Set("messages", []any{NewObject().Set("role", "user").Set("content", content)})
	payload.Set("max_tokens", 16)
	payload.Set("temperature", 0.2)
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Content-Type":  "application/json",
	}
	resp, err := PostChatAdaptive(ctx, opts.HTTPClient, url, headers, payload, timeout)
	if err != nil {
		return "", classifyProbeError(err)
	}
	return probeChatResponse(resp)
}

// TestSpeechCapability 对齐 _test_speech：multipart 上传静音 WAV 到 /audio/transcriptions。
func TestSpeechCapability(ctx context.Context, opts TestCapabilityHTTPOptions, baseURL, apiKey, model string) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	url := baseURL + "/audio/transcriptions"
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", `form-data; name="file"; filename="silence.wav"`)
	header.Set("Content-Type", "audio/wav")
	part, err := writer.CreatePart(header)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(TEST_WAV_BYTES); err != nil {
		return "", err
	}
	if err := writer.WriteField("model", model); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Content-Type":  writer.FormDataContentType(),
	}
	resp, err := doPostRaw(ctx, opts.HTTPClient, url, headers, body.Bytes(), timeout)
	if err != nil {
		return "", classifyProbeError(err)
	}
	if resp.StatusCode >= 400 {
		return "", &testUpstreamHTTPError{StatusCode: resp.StatusCode, Body: resp.Text()}
	}
	parsed, err := ParseJSONValue(resp.Text())
	if err != nil {
		return "", err
	}
	obj, ok := parsed.(*Object)
	if !ok {
		return "", &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'get'", pythonTypeName(parsed))}
	}
	rawText, exists := obj.Get("text")
	if !exists || rawText == nil {
		return "", nil
	}
	if s, ok := rawText.(string); ok {
		return strings.TrimSpace(s), nil
	}
	if !truthy(rawText) {
		return "", nil
	}
	return "", &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'strip'", pythonTypeName(rawText))}
}
