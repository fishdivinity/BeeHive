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
	ProviderID                    string
	BaseURL                       string
	APIKey                        string
	Model                         string
	Name                          *string
	TemplateID                    *string
	Protocol                      string
	ThinkingWireStyle             string
	ThinkingControl               string
	SupportedEfforts              []string
	ThinkingMode                  string
	ThinkingEffort                string
	IsKnownPreset                 bool
	ExplicitlyUnsupportedThinking bool
	DomesticOnly                  bool
}

// ResolveChatProvider 对齐 resolve_chat_provider：chat 场景优先 chatProviderId，回退 textProviderId。
func ResolveChatProvider(aiConfigJSON *string, domesticOnly ...bool) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "chat", domesticOnly...)
}

// ResolveTextProvider 对齐 resolve_text_provider：文本记账独立使用 text 场景。
func ResolveTextProvider(aiConfigJSON *string, domesticOnly ...bool) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "text", domesticOnly...)
}

// ResolveVisionProvider 对齐 resolve_vision_provider（kind=vision）。
func ResolveVisionProvider(aiConfigJSON *string, domesticOnly ...bool) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "vision", domesticOnly...)
}

// ResolveSpeechProvider 对齐 _resolve_provider_by_kind(kind="speech")。
func ResolveSpeechProvider(aiConfigJSON *string, domesticOnly ...bool) (*ChatProviderConfig, error) {
	return resolveProviderByKind(aiConfigJSON, "speech", domesticOnly...)
}

func resolveProviderByKind(aiConfigJSON *string, kind string, domesticOnly ...bool) (*ChatProviderConfig, error) {
	domestic := len(domesticOnly) > 0 && domesticOnly[0]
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

	binding := asObjectField(cfg, "binding")
	if binding == nil {
		binding = NewObject()
	}
	thinking := asObjectField(cfg, "thinking")
	if thinking == nil {
		thinking = NewObject()
	}

	var providerID, boundModelID, legacyModelKey, bindingDesc string
	switch kind {
	case "chat":
		providerID = cleanStrField(binding, "chatProviderId")
		if providerID != "" {
			boundModelID = cleanStrField(binding, "chatModelId")
		} else {
			providerID = cleanStrField(binding, "textProviderId")
			boundModelID = cleanStrField(binding, "textModelId")
		}
		legacyModelKey = "textModel"
		bindingDesc = "chatProviderId/textProviderId"
	case "text":
		providerID = cleanStrField(binding, "textProviderId")
		boundModelID = cleanStrField(binding, "textModelId")
		legacyModelKey = "textModel"
		bindingDesc = "textProviderId"
	case "vision":
		providerID = cleanStrField(binding, "visionProviderId")
		boundModelID = cleanStrField(binding, "visionModelId")
		legacyModelKey = "visionModel"
		bindingDesc = "visionProviderId"
	case "speech":
		providerID = cleanStrField(binding, "speechProviderId")
		boundModelID = cleanStrField(binding, "speechModelId")
		legacyModelKey = "audioModel"
		bindingDesc = "speechProviderId"
	default:
		return nil, notFound(fmt.Sprintf("unsupported provider kind: %q", kind))
	}
	if providerID == "" {
		return nil, notFound(fmt.Sprintf("%s not bound", bindingDesc))
	}
	if providerID == OnDeviceProviderID {
		return nil, notFound("on-device provider is unavailable on cloud")
	}

	providers := asListField(cfg, "providers")
	var matched *Object
	for _, item := range providers {
		p, ok := item.(*Object)
		if !ok {
			continue
		}
		idRaw, _ := p.Get("id")
		if pythonEquals(idRaw, providerID) {
			matched = p
			break
		}
	}
	if matched == nil {
		return nil, notFound(fmt.Sprintf("provider %s not found", pythonRepr(sanitizeErrorMessage(providerID, domestic))))
	}
	protocol := resolveProtocol(matched)
	if protocol == protocolOnDevice {
		return nil, notFound("on-device provider is unavailable on cloud")
	}
	if isProviderUnavailable(matched, domestic) {
		return nil, notFound(UnavailableProviderMessage)
	}

	apiKey := cleanStrField(matched, "apiKey")
	baseURL := cleanStrField(matched, "baseUrl")
	model := resolveModelForKind(matched, kind, boundModelID, domestic)
	providerRepr := pythonRepr(providerID)
	if apiKey == "" {
		return nil, notFound(fmt.Sprintf("provider %s apiKey empty", providerRepr))
	}
	if baseURL == "" {
		return nil, notFound(fmt.Sprintf("provider %s baseUrl empty", providerRepr))
	}
	if model == "" {
		return nil, notFound(fmt.Sprintf("provider %s %s empty", providerRepr, legacyModelKey))
	}
	if !isModelAllowed(model, "", domestic) {
		return nil, notFound(UnavailableProviderMessage)
	}

	template := resolveTemplate(cleanStrField(matched, "templateId"), providerID, baseURL)
	isKnownPreset := template != nil && !template.IsCustom
	wireStyle := thinkingWireStyleFor(matched)
	thinkingControl, supportedEfforts := InferThinkingControl(matched, model)
	explicitlyUnsupported := false
	if saved := findSavedModel(matched, model); saved != nil {
		explicitlyUnsupported = cleanStrField(saved, "thinkingControl") == thinkingControlUnsupported
	}
	thinkingMode := thinkingDefaultModeFollow
	thinkingEffort := thinkingDefaultEffort
	switch kind {
	case "chat":
		if raw := cleanStrField(thinking, "thinkingMode"); validThinkingMode(raw) {
			thinkingMode = raw
		}
		if raw := cleanStrField(thinking, "thinkingEffort"); validThinkingEffort(raw) {
			thinkingEffort = raw
		}
	case "text", "vision":
		thinkingMode = "off"
		if raw := cleanStrField(thinking, "bookkeepingThinkingMode"); validThinkingMode(raw) {
			thinkingMode = raw
		}
		thinkingEffort = thinkingDefaultEffort
	default:
		thinkingMode = thinkingDefaultModeFollow
		thinkingEffort = thinkingDefaultEffort
	}
	out := &ChatProviderConfig{
		ProviderID:                    providerID,
		BaseURL:                       strings.TrimRight(baseURL, "/"),
		APIKey:                        apiKey,
		Model:                         model,
		Protocol:                      protocol,
		ThinkingWireStyle:             wireStyle,
		ThinkingControl:               thinkingControl,
		SupportedEfforts:              supportedEfforts,
		ThinkingMode:                  thinkingMode,
		ThinkingEffort:                thinkingEffort,
		IsKnownPreset:                 isKnownPreset,
		ExplicitlyUnsupportedThinking: explicitlyUnsupported,
		DomesticOnly:                  domestic,
	}
	if templateID := cleanStrField(matched, "templateId"); templateID != "" {
		out.TemplateID = &templateID
	} else if template != nil {
		id := template.ID
		out.TemplateID = &id
	}
	if nameRaw, ok := matched.Get("name"); ok && nameRaw != nil {
		name := pythonStr(nameRaw)
		out.Name = &name
	}
	return out, nil
}

func validThinkingMode(value string) bool {
	_, ok := validThinkingModes[value]
	return ok
}

func validThinkingEffort(value string) bool {
	_, ok := validThinkingEfforts[value]
	return ok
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
