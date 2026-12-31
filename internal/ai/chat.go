package ai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/netguard"
)

const (
	requiredKeyModel         = "model"
	requiredKeyMessages      = "messages"
	requiredKeyStream        = "stream"
	maxParamStrips           = 4
	maxProviderResponseBytes = 8 << 20
	maxProviderErrorBytes    = 64 << 10
	maxProviderStreamBytes   = 32 << 20
	maxProviderSSELineBytes  = 4 << 20
)

var requiredChatKeys = map[string]struct{}{
	requiredKeyModel:    {},
	requiredKeyMessages: {},
	requiredKeyStream:   {},
}

var (
	jsonBlockRe   = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")
	firstObjectRe = regexp.MustCompile(`(?s)\{.*\}`)
)

// NewHTTPClient 构造用户可控 AI provider 用的 HTTP client：
// 不跟随重定向、不使用环境代理，并在拨号时校验目标地址是否符合白名单。
// 默认只允许公网目标；本地模型等私网地址必须由调用方显式传入允许列表。
func NewHTTPClient(verifySSL bool, allowlists ...string) *http.Client {
	policy, err := netguard.ParseAllowlist(strings.Join(allowlists, ","))
	if err != nil {
		// 配置校验应已拒绝非法白名单；这里失败时按空列表继续，保持默认拒绝私网。
		policy = &netguard.Policy{}
	}
	return policy.HTTPClient(verifySSL)
}

// newEmbeddingHTTPClient 供部署方配置的 embedding 地址使用；该地址不是
// 普通用户可控输入，因此不受 provider 私网白名单约束，但仍不跟随重定向。
func newEmbeddingHTTPClient(verifySSL bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if !verifySSL {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 对应 AI_HTTP_VERIFY_SSL=false
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type transportTimeoutError struct{ err error }

func (e *transportTimeoutError) Error() string { return e.err.Error() }
func (e *transportTimeoutError) Unwrap() error { return e.err }

type transportNetworkError struct{ err error }

func (e *transportNetworkError) Error() string { return e.err.Error() }
func (e *transportNetworkError) Unwrap() error { return e.err }

type transportResponseTooLargeError struct{}

func (*transportResponseTooLargeError) Error() string { return "provider response too large" }

var errProviderStreamTooLarge = errors.New("provider stream too large")

func isTimeoutError(err error) bool {
	if _, ok := errors.AsType[*transportTimeoutError](err); ok {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// HTTPResult 是一次上游 HTTP 响应（body 已完整读出）。
type HTTPResult struct {
	StatusCode int
	Body       []byte
	Header     http.Header
}

// Text 对齐 httpx Response.text 的 utf-8 解码文本。
func (r *HTTPResult) Text() string { return string(r.Body) }

func doPostRaw(ctx context.Context, client *http.Client, url string, headers map[string]string, body []byte, timeout time.Duration) (*HTTPResult, error) {
	if client == nil {
		client = NewHTTPClient(true)
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, &transportNetworkError{err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if isTimeoutError(err) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, &transportTimeoutError{err: err}
		}
		return nil, &transportNetworkError{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponseBytes+1))
	if err != nil {
		if isTimeoutError(err) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, &transportTimeoutError{err: err}
		}
		return nil, &transportNetworkError{err: err}
	}
	if len(raw) > maxProviderResponseBytes {
		return nil, &transportResponseTooLargeError{}
	}
	return &HTTPResult{StatusCode: resp.StatusCode, Body: raw, Header: resp.Header}, nil
}

// RejectedParam 对齐 provider_client._rejected_param。
// 返回空串表示不是可摘的参数问题。
func RejectedParam(payload *Object, statusCode int, body string) string {
	if statusCode < 400 || payload == nil {
		return ""
	}
	// 1) 结构化：{"error": {"param": "temperature", ...}}
	if parsed, err := ParseJSONValue(body); err == nil {
		if obj, ok := parsed.(*Object); ok {
			if rawErr, ok := obj.Get("error"); ok {
				if errObj, ok := rawErr.(*Object); ok {
					if rawParam, ok := errObj.Get("param"); ok {
						if param, ok := rawParam.(string); ok {
							if payload.Has(param) {
								if _, required := requiredChatKeys[param]; !required {
									return param
								}
							}
						}
					}
				}
			}
		}
	}
	// 2) 文案回退：按候选键长度降序匹配，避免 thinking 抢先匹配 enable_thinking。
	low := strings.ToLower(body)
	keys := make([]string, 0, len(payload.Keys))
	for _, key := range payload.Keys {
		if _, required := requiredChatKeys[key]; required {
			continue
		}
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, key := range keys {
		if strings.Contains(low, strings.ToLower(key)) {
			return key
		}
	}
	// 3) 思考/推理参数的自然语言报错兜底。
	if statusCode == 400 || statusCode == 422 {
		if payload.Has("reasoning_effort") && (strings.Contains(low, "reasoning effort") ||
			strings.Contains(low, "reasoning_effort") || strings.Contains(low, "reasoning")) {
			return "reasoning_effort"
		}
		if payload.Has("enable_thinking") && (strings.Contains(low, "enable thinking") || strings.Contains(low, "thinking")) {
			return "enable_thinking"
		}
		if payload.Has("thinking") && (strings.Contains(low, "thinking") || strings.Contains(low, "reasoning")) {
			return "thinking"
		}
	}
	return ""
}

// PostChatAdaptive 对齐 provider_client._post_chat_adaptive：
// 4xx 且上游点名了可摘可选参数时删键重发，最多摘 3 次（最多 4 个 POST）。
func PostChatAdaptive(ctx context.Context, client *http.Client, url string, headers map[string]string, payload *Object, timeout time.Duration) (*HTTPResult, error) {
	current := payload.Clone()
	body, err := json.Marshal(current)
	if err != nil {
		return nil, err
	}
	resp, err := doPostRaw(ctx, client, url, headers, body, timeout)
	if err != nil {
		return nil, err
	}
	for range maxParamStrips {
		if resp.StatusCode < 400 {
			return resp, nil
		}
		param := RejectedParam(current, resp.StatusCode, resp.Text())
		if param == "" {
			return resp, nil
		}
		current = current.Without(param)
		body, err = json.Marshal(current)
		if err != nil {
			return nil, err
		}
		resp, err = doPostRaw(ctx, client, url, headers, body, timeout)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// TryParseJSON 对齐 provider_client._try_parse_json 的三级抽取。
// 返回 *Object / []any；无法抽取返回 nil。
func TryParseJSON(raw string) any {
	if raw == "" {
		return nil
	}
	// 1. 直接 json.loads
	if parsed, err := ParseJSONValue(raw); err == nil {
		switch parsed.(type) {
		case *Object, []any:
			return parsed
		}
	}
	// 2. ```json ... ``` 代码块
	if m := jsonBlockRe.FindStringSubmatch(raw); m != nil {
		candidate := strings.TrimSpace(m[1])
		if parsed, err := ParseJSONValue(candidate); err == nil {
			switch parsed.(type) {
			case *Object, []any:
				return parsed
			}
		}
	}
	// 3. 贪婪 { ... } 对象回退
	if m := firstObjectRe.FindString(raw); m != "" {
		if parsed, err := ParseJSONValue(m); err == nil {
			switch parsed.(type) {
			case *Object, []any:
				return parsed
			}
		}
	}
	return nil
}

// ChatCallOptions 是 CallChatJSON 的可注入依赖。
type ChatCallOptions struct {
	HTTPClient     *http.Client
	Timeout        time.Duration // 默认 30s（每次 HTTP 请求）
	MaxAttempts    int           // 0 → 默认 2（attempt0 + 重试 1 次）
	Now            func() time.Time
	ThinkingMode   *string
	ThinkingEffort *string
}

func extractChatContent(data any) (string, error) {
	obj, ok := data.(*Object)
	if !ok {
		return "", &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'get'", pythonTypeName(data))}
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
	contentRaw, exists := message.Get("content")
	if !exists || contentRaw == nil {
		return "", nil
	}
	if s, ok := contentRaw.(string); ok {
		return s, nil
	}
	if !truthy(contentRaw) {
		return "", nil
	}
	return "", &InternalError{Message: fmt.Sprintf("chat response content is not a string (%s)", pythonTypeName(contentRaw))}
}

// CallChatJSON 对齐 provider_client.call_chat_json：
// attempt0 带 response_format 且 temperature=0.2，重试去掉 response_format 且 temperature=0.05。
func CallChatJSON(ctx context.Context, cfg *ChatProviderConfig, messages []ChatMessage, opts ChatCallOptions) (any, error) {
	if cfg == nil {
		return nil, &InternalError{Message: "missing chat provider config"}
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(true)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxRetries := maxAttempts - 1
	url := cfg.BaseURL + "/chat/completions"
	headers := map[string]string{
		"Authorization": "Bearer " + cfg.APIKey,
		"Content-Type":  "application/json",
	}
	thinking := thinkingParamsForConfig(cfg, opts.ThinkingMode, opts.ThinkingEffort)
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		temperature := 0.05
		if attempt == 0 {
			temperature = 0.2
		}
		payload := NewObject()
		payload.Set("model", cfg.Model)
		payload.Set("messages", messages)
		payload.Set("temperature", temperature)
		if attempt == 0 {
			payload.Set("response_format", NewObject().Set("type", "json_object"))
		}
		for k, v := range thinking {
			payload.Set(k, v)
		}
		startedAt := nowFn()
		resp, err := PostChatAdaptive(ctx, client, url, headers, payload, timeout)
		if err != nil {
			if isTimeoutError(err) {
				elapsed := nowFn().Sub(startedAt)
				lastErr = &ChatProviderError{Message: sanitizeErrorMessage(fmt.Sprintf(
					"provider %s timed out after %.1fs", cfg.ProviderID, elapsed.Seconds()), cfg.DomesticOnly)}
				if attempt < maxRetries {
					continue
				}
				return nil, lastErr
			}
			if _, ok := errors.AsType[*transportResponseTooLargeError](err); ok {
				return nil, &ChatProviderError{Message: fmt.Sprintf("provider %s response too large", cfg.ProviderID)}
			}
			message := fmt.Sprintf("provider %s network error", cfg.ProviderID)
			if errors.Is(err, netguard.ErrBlocked) {
				message = fmt.Sprintf("provider %s target is not allowed by network policy", cfg.ProviderID)
			}
			return nil, &ChatProviderError{Message: sanitizeErrorMessage(message, cfg.DomesticOnly)}
		}
		if resp.StatusCode >= 400 {
			return nil, &ChatProviderError{Message: sanitizeErrorMessage(fmt.Sprintf(
				"provider %s returned HTTP %d", cfg.ProviderID, resp.StatusCode), cfg.DomesticOnly)}
		}
		parsedResp, err := ParseJSONValue(resp.Text())
		if err != nil {
			return nil, &InternalError{Message: fmt.Sprintf("provider response is not valid JSON: %s", err.Error())}
		}
		content, err := extractChatContent(parsedResp)
		if err != nil {
			return nil, err
		}
		if parsed := TryParseJSON(content); parsed != nil {
			return parsed, nil
		}
		lastErr = &JSONParseFailedError{
			Message: fmt.Sprintf("LLM did not return parseable JSON (attempt %d); raw[:120]=%s",
				attempt+1, pythonRepr(truncRunes(content, 120))),
			RawContent: content,
		}
	}
	if lastErr == nil {
		lastErr = &JSONParseFailedError{Message: "unknown JSON parse failure"}
	}
	return nil, lastErr
}

// StreamOptions 注入流式 chat 的 HTTP client 与超时（默认 30s 无数据/无响应即超时）。
type StreamOptions struct {
	HTTPClient     *http.Client
	Timeout        time.Duration
	ThinkingMode   *string
	ThinkingEffort *string
}

// StreamChatCompletion 对齐 provider_client.stream_chat_completion：
// 逐段 yield 增量 content；可摘参数重开流最多 4 次请求；错误统一 ChatProviderError。
func StreamChatCompletion(ctx context.Context, cfg *ChatProviderConfig, messages []ChatMessage, opts StreamOptions, yield func(string) error) error {
	if cfg == nil {
		return &InternalError{Message: "missing chat provider config"}
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(true)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	url := cfg.BaseURL + "/chat/completions"
	headers := map[string]string{
		"Authorization": "Bearer " + cfg.APIKey,
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
	}
	basePayload := NewObject()
	basePayload.Set("model", cfg.Model)
	basePayload.Set("messages", messages)
	basePayload.Set("stream", true)
	basePayload.Set("temperature", 0.3)
	for k, v := range thinkingParamsForConfig(cfg, opts.ThinkingMode, opts.ThinkingEffort) {
		basePayload.Set(k, v)
	}
	attemptPayload := basePayload.Clone()

	for iter := 0; iter <= maxParamStrips; iter++ {
		resp, cancel, err := startStream(ctx, client, url, headers, attemptPayload, timeout)
		if err != nil {
			message := fmt.Sprintf("provider %s network error", cfg.ProviderID)
			if errors.Is(err, netguard.ErrBlocked) {
				message = fmt.Sprintf("provider %s target is not allowed by network policy", cfg.ProviderID)
			}
			return &ChatProviderError{Message: sanitizeErrorMessage(message, cfg.DomesticOnly)}
		}
		if resp.StatusCode >= 400 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBytes))
			_ = resp.Body.Close()
			cancel()
			body := string(raw)
			param := RejectedParam(attemptPayload, resp.StatusCode, body)
			if param == "" {
				return &ChatProviderError{Message: sanitizeErrorMessage(fmt.Sprintf(
					"provider %s returned HTTP %d", cfg.ProviderID, resp.StatusCode), cfg.DomesticOnly)}
			}
			attemptPayload = attemptPayload.Without(param)
			continue
		}
		err = readSSEStream(ctx, resp, cancel, timeout, yield)
		if err != nil {
			return err
		}
		return nil
	}
	return &ChatProviderError{Message: sanitizeErrorMessage(fmt.Sprintf("provider %s stream failed after stripping params", cfg.ProviderID), cfg.DomesticOnly)}
}

func thinkingParamsForConfig(cfg *ChatProviderConfig, modeOverride, effortOverride *string) map[string]any {
	if cfg == nil {
		return nil
	}
	mode := cfg.ThinkingMode
	if modeOverride != nil {
		mode = *modeOverride
	}
	effort := cfg.ThinkingEffort
	if effortOverride != nil {
		effort = *effortOverride
	}
	if effort == "" {
		effort = thinkingDefaultEffort
	}
	return BuildThinkingParams(ThinkingParamsOptions{
		ModelID:               cfg.Model,
		Mode:                  mode,
		Effort:                effort,
		ThinkingControl:       cfg.ThinkingControl,
		SupportedEfforts:      cfg.SupportedEfforts,
		ThinkingWireStyle:     cfg.ThinkingWireStyle,
		IsKnownPreset:         boolPtr(cfg.IsKnownPreset),
		ExplicitlyUnsupported: boolPtr(cfg.ExplicitlyUnsupportedThinking),
		Protocol:              cfg.Protocol,
	})
}

func startStream(ctx context.Context, client *http.Client, url string, headers map[string]string, payload *Object, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	type result struct {
		resp *http.Response
		err  error
	}
	ch := make(chan result)
	abandon := make(chan struct{})
	go func() {
		resp, err := client.Do(req)
		res := result{resp: resp, err: err}
		select {
		case ch <- res:
		case <-abandon:
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		if r.err != nil {
			cancel()
			if isTimeoutError(r.err) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
				return nil, nil, &transportTimeoutError{err: r.err}
			}
			return nil, nil, &transportNetworkError{err: r.err}
		}
		return r.resp, cancel, nil
	case <-timer.C:
		cancel()
		close(abandon)
		return nil, nil, &transportTimeoutError{err: errors.New("timed out waiting for response headers")}
	case <-ctx.Done():
		cancel()
		close(abandon)
		return nil, nil, &transportNetworkError{err: ctx.Err()}
	}
}

func readSSEStream(ctx context.Context, resp *http.Response, cancel context.CancelFunc, timeout time.Duration, yield func(string) error) error {
	type lineMsg struct {
		line string
		err  error
		done bool
	}
	lines := make(chan lineMsg)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(lines)
		limited := &io.LimitedReader{R: resp.Body, N: maxProviderStreamBytes + 1}
		scanner := bufio.NewScanner(limited)
		scanner.Buffer(make([]byte, 64*1024), maxProviderSSELineBytes)
		for scanner.Scan() {
			select {
			case lines <- lineMsg{line: scanner.Text()}:
			case <-stopReader:
				return
			}
		}
		err := scanner.Err()
		if err == nil && limited.N == 0 {
			err = errProviderStreamTooLarge
		}
		select {
		case lines <- lineMsg{err: err, done: true}:
		case <-stopReader:
		}
	}()
	defer func() {
		close(stopReader)
		cancel()
		_ = resp.Body.Close()
		<-readerDone
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var (
		readErr  error
		timedOut bool
		yieldErr error
		finished bool
	)
loop:
	for {
		select {
		case msg, ok := <-lines:
			if !ok {
				break loop
			}
			if msg.done {
				if msg.err != nil {
					if isTimeoutError(msg.err) {
						timedOut = true
					} else {
						readErr = msg.err
					}
				}
				break loop
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timeout)
			line := strings.TrimSpace(msg.line)
			if line == "" || !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(line[len("data:"):])
			if payload == "[DONE]" {
				finished = true
				break loop
			}
			chunk, err := ParseJSONValue(payload)
			if err != nil {
				continue
			}
			chunkObj, ok := chunk.(*Object)
			if !ok {
				continue
			}
			choicesRaw, _ := chunkObj.Get("choices")
			if !truthy(choicesRaw) {
				continue
			}
			choices, ok := choicesRaw.([]any)
			if !ok || len(choices) == 0 {
				continue
			}
			first, ok := asObject(choices[0])
			if !ok {
				continue
			}
			deltaRaw, _ := first.Get("delta")
			if !truthy(deltaRaw) {
				continue
			}
			delta, ok := asObject(deltaRaw)
			if !ok {
				continue
			}
			contentRaw, exists := delta.Get("content")
			if !exists || !truthy(contentRaw) {
				continue
			}
			content, ok := contentRaw.(string)
			if !ok || content == "" {
				continue
			}
			if err := yield(content); err != nil {
				yieldErr = err
				break loop
			}
		case <-timer.C:
			timedOut = true
			break loop
		case <-ctx.Done():
			readErr = ctx.Err()
			break loop
		}
	}
	if yieldErr != nil {
		return yieldErr
	}
	if timedOut {
		return &ChatProviderError{Message: "network error: read timed out"}
	}
	if readErr != nil {
		if errors.Is(readErr, errProviderStreamTooLarge) || errors.Is(readErr, bufio.ErrTooLong) {
			return &ChatProviderError{Message: "provider response too large"}
		}
		return &ChatProviderError{Message: "network error: read failed"}
	}
	_ = finished
	return nil
}
