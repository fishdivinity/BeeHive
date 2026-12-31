package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

const (
	discoverMaxPages    = 5
	discoverTimeout     = 15 * time.Second
	discoverMaxErrorLen = 160
)

// DiscoverModelsRequest 对齐上游 DiscoverModelsRequest。
type DiscoverModelsRequest struct {
	BaseURL    string `json:"baseUrl"`
	APIKey     string `json:"apiKey"`
	TemplateID string `json:"templateId"`
	Protocol   string `json:"protocol"`
	ProviderID string `json:"providerId"`
}

// DiscoverModelsResponse 对齐上游 DiscoverModelsResponse。
type DiscoverModelsResponse struct {
	Success       bool             `json:"success"`
	Models        []map[string]any `json:"models"`
	ErrorCode     *string          `json:"error_code"`
	ErrorMessage  *string          `json:"error_message"`
	LatencyMs     int              `json:"latency_ms"`
	ListSupported bool             `json:"list_supported"`
}

func discoverFailure(code, message string, listSupported bool, latency int) *DiscoverModelsResponse {
	var codePtr, msgPtr *string
	if code != "" {
		codePtr = &code
	}
	if message != "" {
		msgPtr = &message
	}
	return &DiscoverModelsResponse{
		Success:       false,
		Models:        []map[string]any{},
		ErrorCode:     codePtr,
		ErrorMessage:  msgPtr,
		LatencyMs:     latency,
		ListSupported: listSupported,
	}
}

// DiscoverModels 实现 /ai/discover-models；除用户级限流返回 429 外统一 200 + success=false。
func (s *Service) DiscoverModels(ctx context.Context, userID string, req DiscoverModelsRequest) (*DiscoverModelsResponse, *httpx.APIError) {
	if !s.discoverRateLimiter.Allow(userID) {
		e := &httpx.APIError{Status: http.StatusTooManyRequests}
		return nil, e.WithExtra("error_code", "AI_DISCOVER_RATE_LIMITED")
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	apiKey := strings.TrimSpace(req.APIKey)
	providerID := strings.TrimSpace(req.ProviderID)
	templateID := strings.TrimSpace(req.TemplateID)
	protocol := strings.TrimSpace(req.Protocol)
	if providerID == OnDeviceProviderID || protocol == protocolOnDevice {
		return discoverFailure("AI_DISCOVER_UNSUPPORTED",
			"on-device provider does not support remote model discovery", false, 0), nil
	}
	if baseURL == "" || apiKey == "" {
		return discoverFailure("AI_DISCOVER_MISSING_FIELDS", "baseUrl or apiKey empty", true, 0), nil
	}
	if isDisallowedEndpoint(baseURL, s.domesticOnly) ||
		containsDisallowedBrand(providerID, s.domesticOnly) ||
		containsDisallowedBrand(templateID, s.domesticOnly) {
		return discoverFailure("AI_DISCOVER_PROVIDER_UNAVAILABLE", UnavailableProviderMessage, true, 0), nil
	}
	if ok, urlErr := ValidateProviderBaseURL(ctx, baseURL); !ok {
		return discoverFailure("AI_DISCOVER_NETWORK", urlErr, true, 0), nil
	}

	normalizedBase := strings.TrimRight(baseURL, "/")
	endpoint := normalizedBase + "/models"
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
	}
	started := s.clock()
	latency := func() int { return int(s.clock().Sub(started) / time.Millisecond) }
	discovered := map[string]map[string]any{}
	seenCursors := map[string]struct{}{}
	var query map[string]string
	for page := 0; page < discoverMaxPages; page++ {
		resp, err := doGetRaw(ctx, s.httpClient, endpoint, headers, query, discoverTimeout)
		if err != nil {
			code := "AI_DISCOVER_UNKNOWN"
			if isTimeoutError(err) {
				code = "AI_DISCOVER_TIMEOUT"
			} else if errors.Is(err, context.DeadlineExceeded) {
				code = "AI_DISCOVER_TIMEOUT"
			} else if _, ok := errors.AsType[*transportResponseTooLargeError](err); !ok {
				code = "AI_DISCOVER_NETWORK"
			}
			return discoverFailure(code, redactSecret(sanitizeErrorMessage(err.Error(), s.domesticOnly), apiKey), true, latency()), nil
		}
		if resp.StatusCode >= 400 {
			code, listSupported := mapDiscoverStatusError(resp.StatusCode)
			return discoverFailure(code,
				redactSecret(formatDiscoverUpstreamError(resp.StatusCode, resp.Text(), s.domesticOnly), apiKey),
				listSupported, latency()), nil
		}
		payload, err := ParseJSONValue(resp.Text())
		if err != nil {
			return discoverFailure("AI_DISCOVER_UNSUPPORTED", "invalid JSON response from /models", false, latency()), nil
		}
		rawList, root := extractDiscoveryList(payload)
		if rawList == nil {
			return discoverFailure("AI_DISCOVER_UNSUPPORTED", "unsupported /models response shape", false, latency()), nil
		}
		var lastID any
		for _, item := range rawList {
			switch value := item.(type) {
			case string:
				if strings.TrimSpace(value) != "" {
					lastID = strings.TrimSpace(value)
				}
			case *Object:
				rawID := firstNonEmptyValue([]any{
					mustGet(value, "id"), mustGet(value, "model"), mustGet(value, "model_id"), mustGet(value, "name"),
				})
				if rawID != nil {
					lastID = rawID
				}
			}
			normalized := NormalizeDiscoveredModel(item, templateID, normalizedBase, s.domesticOnly)
			if normalized == nil {
				continue
			}
			id, _ := normalized["id"].(string)
			if _, exists := discovered[id]; !exists {
				discovered[id] = normalized
			}
		}
		next := extractDiscoveryNextQuery(root, lastID)
		if len(next) == 0 {
			break
		}
		sig := stableQuerySignature(next)
		if _, seen := seenCursors[sig]; seen {
			break
		}
		seenCursors[sig] = struct{}{}
		query = next
	}

	models := make([]map[string]any, 0, len(discovered))
	for _, item := range discovered {
		models = append(models, item)
	}
	sort.SliceStable(models, func(i, j int) bool {
		return strings.ToLower(fmt.Sprint(models[i]["id"])) < strings.ToLower(fmt.Sprint(models[j]["id"]))
	})
	return &DiscoverModelsResponse{
		Success:       true,
		Models:        models,
		ErrorCode:     nil,
		ErrorMessage:  nil,
		LatencyMs:     latency(),
		ListSupported: true,
	}, nil
}

func mapDiscoverStatusError(statusCode int) (string, bool) {
	switch statusCode {
	case 401, 403:
		return "AI_DISCOVER_AUTH", true
	case 402, 429:
		return "AI_DISCOVER_QUOTA", true
	case 404, 405, 501:
		return "AI_DISCOVER_UNSUPPORTED", false
	default:
		return "AI_DISCOVER_UNKNOWN", true
	}
}

func formatDiscoverUpstreamError(statusCode int, body string, domesticOnly bool) string {
	detail := ""
	if strings.TrimSpace(body) != "" {
		if parsed, err := ParseJSONValue(body); err == nil {
			if obj, ok := parsed.(*Object); ok {
				if rawErr, exists := obj.Get("error"); exists {
					switch errVal := rawErr.(type) {
					case *Object:
						detail = firstNonEmptyStr(mustGet(errVal, "message"), mustGet(errVal, "msg"), mustGet(errVal, "detail"))
					case string:
						detail = strings.TrimSpace(errVal)
					}
				}
				if detail == "" {
					detail = firstNonEmptyStr(mustGet(obj, "message"), mustGet(obj, "msg"), mustGet(obj, "detail"))
				}
			}
		}
	}
	summary := fmt.Sprintf("HTTP %d", statusCode)
	if detail != "" {
		detail = strings.Join(strings.Fields(detail), " ")
		sanitized := sanitizeErrorMessage(detail, domesticOnly)
		if sanitized != "" {
			summary = fmt.Sprintf("HTTP %d: %s", statusCode, sanitized)
		}
	}
	return truncRunes(summary, discoverMaxErrorLen)
}

func extractDiscoveryList(payload any) ([]any, *Object) {
	switch value := payload.(type) {
	case []any:
		return value, nil
	case *Object:
		for _, key := range []string{"data", "models", "result"} {
			if raw, ok := value.Get(key); ok {
				if list, ok := raw.([]any); ok {
					return list, value
				}
			}
		}
		if rawOutput, ok := value.Get("output"); ok {
			if output, ok := rawOutput.(*Object); ok {
				if rawModels, ok := output.Get("models"); ok {
					if list, ok := rawModels.([]any); ok {
						return list, value
					}
				}
			}
		}
	}
	return nil, nil
}

func discoveryRootValue(root *Object, key string) any {
	if root == nil {
		return nil
	}
	if value, ok := root.Get(key); ok {
		return value
	}
	if rawOutput, ok := root.Get("output"); ok {
		if output, ok := rawOutput.(*Object); ok {
			if value, ok := output.Get(key); ok {
				return value
			}
		}
	}
	return nil
}

func extractDiscoveryNextQuery(root *Object, lastID any) map[string]string {
	if root == nil {
		return nil
	}
	if value := firstNonEmptyValue([]any{
		discoveryRootValue(root, "next_page_token"), discoveryRootValue(root, "nextPageToken"),
		discoveryRootValue(root, "next_page_token"), discoveryRootValue(root, "nextPageToken"),
	}); value != nil {
		return map[string]string{"page_token": fmt.Sprint(value)}
	}
	if value := firstNonEmptyValue([]any{
		discoveryRootValue(root, "next_page"), discoveryRootValue(root, "nextPage"),
	}); value != nil {
		token := fmt.Sprint(value)
		if _, err := fmt.Sscanf(token, "%d", new(int)); err == nil && isDigits(token) {
			return map[string]string{"page": token}
		}
		return map[string]string{"cursor": token}
	}
	if value := firstNonEmptyValue([]any{
		discoveryRootValue(root, "next_cursor"), discoveryRootValue(root, "nextCursor"),
	}); value != nil {
		return map[string]string{"cursor": fmt.Sprint(value)}
	}
	hasMore := false
	for _, key := range []string{"has_more", "hasMore"} {
		if v := discoveryRootValue(root, key); v != nil {
			if b, ok := v.(bool); ok && b {
				hasMore = true
			}
		}
	}
	if !hasMore {
		return nil
	}
	if value := firstNonEmptyValue([]any{discoveryRootValue(root, "cursor")}); value != nil {
		return map[string]string{"cursor": fmt.Sprint(value)}
	}
	last := firstNonEmptyValue([]any{discoveryRootValue(root, "last_id"), discoveryRootValue(root, "lastId"), lastID})
	if last != nil {
		return map[string]string{"after": fmt.Sprint(last)}
	}
	return nil
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func stableQuerySignature(query map[string]string) string {
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, url.QueryEscape(key)+"="+url.QueryEscape(query[key]))
	}
	return strings.Join(parts, "&")
}

// doGetRaw 发 GET 请求；固定不跟随重定向，响应体有界，超时通过 context 控制。
func doGetRaw(ctx context.Context, client *http.Client, rawURL string, headers map[string]string, query map[string]string, timeout time.Duration) (*HTTPResult, error) {
	if client == nil {
		client = NewHTTPClient(true)
	}
	finalURL := rawURL
	if len(query) > 0 {
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, &transportNetworkError{err: err}
		}
		values := u.Query()
		for key, value := range query {
			values.Set(key, value)
		}
		u.RawQuery = values.Encode()
		finalURL = u.String()
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, finalURL, nil)
	if err != nil {
		return nil, &transportNetworkError{err: err}
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := copyClient.Do(req)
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
