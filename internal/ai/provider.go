package ai

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 错误类型对齐上游 services/ai/provider_client.py 与 parse_tx_image.py。
// HTTP 层用 MapError 转成契约信封。

// NoChatProviderError 表示当前未配置可用的聊天模型（上游 AI_NO_CHAT_PROVIDER）。
type NoChatProviderError struct{ Message string }

func (e *NoChatProviderError) Error() string { return e.Message }

// NoVisionProviderError 表示当前未配置可用的视觉模型（上游 AI_NO_VISION_PROVIDER）。
type NoVisionProviderError struct{ Message string }

func (e *NoVisionProviderError) Error() string { return e.Message }

// ChatProviderError 是 provider HTTP 失败 / 超时 / 网络错误（上游 502 AI_PROVIDER_ERROR）。
type ChatProviderError struct{ Message string }

func (e *ChatProviderError) Error() string { return e.Message }

// JSONParseFailedError 带 LLM 原始输出（上游 422 AI_PARSE_FAILED，raw 字段）。
type JSONParseFailedError struct {
	Message    string
	RawContent string
}

func (e *JSONParseFailedError) Error() string { return e.Message }

// SchemaInvalidError 是 JSON 合法但 tx_drafts schema 不合法（422 AI_SCHEMA_INVALID）。
type SchemaInvalidError struct{ Message string }

func (e *SchemaInvalidError) Error() string { return e.Message }

// EmbeddingUnavailableError 是服务端未配置 EMBEDDING_API_KEY（503 AI_EMBEDDING_UNAVAILABLE）。
type EmbeddingUnavailableError struct{ Message string }

func (e *EmbeddingUnavailableError) Error() string { return e.Message }

// InternalError 对应上游未捕获异常（FastAPI 500）：保持 500 语义，不伪装成业务错误码。
type InternalError struct{ Message string }

func (e *InternalError) Error() string { return e.Message }

// ChatProviderConfig 对齐上游 ChatProviderConfig。
type ChatProviderConfig struct {
	ProviderID string
	BaseURL    string
	APIKey     string
	Model      string
	Name       *string
}

// ResolveChatProvider 对齐 resolve_chat_provider（kind=text）。
func ResolveChatProvider(aiConfigJSON *string) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "text")
}

// ResolveVisionProvider 对齐 resolve_vision_provider（kind=vision）。
func ResolveVisionProvider(aiConfigJSON *string) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "vision")
}

func resolveProviderByKind(aiConfigJSON *string, kind string) (*ChatProviderConfig, error) {
	notFound := func(msg string) error {
		if kind == "vision" {
			return &NoVisionProviderError{Message: msg}
		}
		return &NoChatProviderError{Message: msg}
	}
	if aiConfigJSON == nil || *aiConfigJSON == "" {
		return nil, notFound(fmt.Sprintf("user has no ai_config (kind=%s)", kind))
	}
	parsed, err := ParseJSONValue(*aiConfigJSON)
	if err != nil {
		// Python 的 JSONDecodeError 文案与 Go 不同，前缀/语义保持一致。
		return nil, notFound(fmt.Sprintf("ai_config_json invalid JSON: %s", err.Error()))
	}
	cfg, ok := parsed.(*Object)
	if !ok {
		return nil, notFound("ai_config not a dict")
	}

	bindingKey := "textProviderId"
	modelKey := "textModel"
	if kind == "vision" {
		bindingKey = "visionProviderId"
		modelKey = "visionModel"
	}

	var binding *Object
	if rawBinding, ok := cfg.Get("binding"); ok {
		if b, ok := rawBinding.(*Object); ok {
			binding = b
		}
	}
	if binding == nil {
		binding = NewObject()
	}
	providerIDRaw, _ := binding.Get(bindingKey)
	if !truthy(providerIDRaw) {
		return nil, notFound(fmt.Sprintf("%s not bound", bindingKey))
	}

	var providers []any
	if rawProviders, ok := cfg.Get("providers"); ok {
		if list, ok := rawProviders.([]any); ok {
			providers = list
		}
	}
	var matched *Object
	for _, item := range providers {
		p, ok := item.(*Object)
		if !ok {
			continue
		}
		idRaw, _ := p.Get("id")
		if pythonEquals(idRaw, providerIDRaw) {
			matched = p
			break
		}
	}
	if matched == nil {
		return nil, notFound(fmt.Sprintf("provider %s not found", pythonRepr(providerIDRaw)))
	}

	apiKey := configString(matched, "apiKey")
	baseURL := configString(matched, "baseUrl")
	model := configString(matched, modelKey)
	providerRepr := pythonRepr(providerIDRaw)
	if apiKey == "" {
		return nil, notFound(fmt.Sprintf("provider %s apiKey empty", providerRepr))
	}
	if baseURL == "" {
		return nil, notFound(fmt.Sprintf("provider %s baseUrl empty", providerRepr))
	}
	if model == "" {
		return nil, notFound(fmt.Sprintf("provider %s %s empty", providerRepr, modelKey))
	}

	out := &ChatProviderConfig{
		ProviderID: pythonStr(providerIDRaw),
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		Model:      model,
	}
	if nameRaw, ok := matched.Get("name"); ok && nameRaw != nil {
		name := pythonStr(nameRaw)
		out.Name = &name
	}
	return out, nil
}

// configString 对齐 `matched.get(key) or ""`：falsy → ""，truthy 非字符串按 Python str 化。
func configString(obj *Object, key string) string {
	raw, _ := obj.Get(key)
	if !truthy(raw) {
		return ""
	}
	return pythonStr(raw)
}

func pythonEquals(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case int64:
		switch bv := b.(type) {
		case int64:
			return av == bv
		case float64:
			return float64(av) == bv
		case bool:
			if bv {
				return av == 1
			}
			return av == 0
		}
		return false
	case float64:
		switch bv := b.(type) {
		case float64:
			return av == bv
		case int64:
			return av == float64(bv)
		}
		return false
	case *Object:
		bv, ok := b.(*Object)
		if !ok || len(av.Keys) != len(bv.Keys) {
			return false
		}
		for _, k := range av.Keys {
			bval, exists := bv.Get(k)
			if !exists || !pythonEquals(av.Values[k], bval) {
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
			if !pythonEquals(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		// JSON 值只来自上面几类；回退到标准库比较。
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		return string(ab) == string(bb)
	}
}

// GetCustomPrompt 对齐 get_user_custom_prompt：仅非空字符串生效，返回原始字符串。
func GetCustomPrompt(aiConfigJSON *string, key string) *string {
	if aiConfigJSON == nil || *aiConfigJSON == "" {
		return nil
	}
	parsed, err := ParseJSONValue(*aiConfigJSON)
	if err != nil {
		return nil
	}
	cfg, ok := parsed.(*Object)
	if !ok {
		return nil
	}
	raw, ok := cfg.Get(key)
	if !ok {
		return nil
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}
