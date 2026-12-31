package ai

import (
	"context"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// OnDeviceProviderID 是 App 端侧模型的保留 provider id；云端不执行它。
const OnDeviceProviderID = "beecount_on_device"

// UnavailableProviderMessage 是合规模式下受限服务商/模型统一的对外文案。
const UnavailableProviderMessage = "当前版本暂不支持该服务或模型"

const (
	protocolStandardChat = "standardChat"
	protocolZhipu        = "zhipu"
	protocolOnDevice     = "onDevice"

	wireStyleThinkingObject       = "thinkingObject"
	wireStyleEnableThinkingBool   = "enableThinkingBool"
	wireStyleReasoningEffort      = "reasoningEffort"
	wireStyleNone                 = "none"
	thinkingControlUnknown        = "unknown"
	thinkingControlUnsupported    = "unsupported"
	thinkingControlToggle         = "toggle"
	thinkingControlEffortLevels   = "effortLevels"
	thinkingControlFixedOn        = "fixedOn"
	thinkingDefaultModeFollow     = "followModel"
	thinkingDefaultEffort         = "high"
	discoveryStandardModels       = "standardModelsEndpoint"
	discoveryEndpointIDOrModels   = "endpointIdOrModels"
	defaultProviderThinkingEffort = "high"
)

var validThinkingModes = map[string]struct{}{
	"off": {}, "followModel": {}, "on": {},
}

var validThinkingEfforts = map[string]struct{}{
	"low": {}, "high": {}, "max": {},
}

var validThinkingControls = map[string]struct{}{
	thinkingControlUnknown: {}, thinkingControlUnsupported: {}, thinkingControlToggle: {},
	thinkingControlEffortLevels: {}, thinkingControlFixedOn: {},
}

var validThinkingWireStyles = map[string]struct{}{
	wireStyleThinkingObject: {}, wireStyleEnableThinkingBool: {},
	wireStyleReasoningEffort: {}, wireStyleNone: {},
}

// ProviderTemplate 对齐上游 presets.AIProviderTemplate。
type ProviderTemplate struct {
	ID                 string
	Name               string
	Subtitle           string
	BaseURL            string
	Protocol           string
	ThinkingWireStyle  string
	Region             string
	DiscoveryStyle     string
	DefaultTextModel   string
	DefaultVisionModel string
	DefaultAudioModel  string
	IsCustom           bool
}

var (
	deepSeekTemplate = ProviderTemplate{
		ID: "deepseek", Name: "DeepSeek", Subtitle: "深度求索",
		BaseURL: "https://api.deepseek.com", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleThinkingObject, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "deepseek-chat",
	}
	aliyunBailianTemplate = ProviderTemplate{
		ID: "aliyun_bailian", Name: "阿里云百炼", Subtitle: "通义千问 · Qwen",
		BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleEnableThinkingBool, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "qwen-plus", DefaultVisionModel: "qwen-vl-plus",
	}
	siliconflowTemplate = ProviderTemplate{
		ID: "siliconflow", Name: "硅基流动", Subtitle: "SiliconFlow",
		BaseURL: "https://api.siliconflow.cn/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleEnableThinkingBool, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "Qwen/Qwen3-8B", DefaultVisionModel: "Qwen/Qwen2.5-VL-7B-Instruct",
		DefaultAudioModel: "FunAudioLLM/SenseVoiceSmall",
	}
	zhipuGLMTemplate = ProviderTemplate{
		ID: "zhipu_glm", Name: "智谱GLM", Subtitle: "智谱开放平台 · Zhipu",
		BaseURL: "https://open.bigmodel.cn/api/paas/v4", Protocol: protocolZhipu,
		ThinkingWireStyle: wireStyleThinkingObject, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "glm-4-flash", DefaultVisionModel: "glm-4v-flash", DefaultAudioModel: "glm-4-voice",
	}
	kimiTemplate = ProviderTemplate{
		ID: "kimi", Name: "Kimi", Subtitle: "月之暗面 · Moonshot",
		BaseURL: "https://api.moonshot.cn/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleThinkingObject, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "kimi-k2.5",
	}
	volcengineArkTemplate = ProviderTemplate{
		ID: "volcengine_ark", Name: "火山方舟", Subtitle: "豆包 · 支持接入点 ID",
		BaseURL: "https://ark.cn-beijing.volces.com/api/v3", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleThinkingObject, Region: "domestic", DiscoveryStyle: discoveryEndpointIDOrModels,
	}
	openAITemplate = ProviderTemplate{
		ID: "openai", Name: "OpenAI", Subtitle: "GPT · o3 / o4-mini",
		BaseURL: "https://api.openai.com/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleReasoningEffort, Region: "international", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "gpt-4o-mini", DefaultVisionModel: "gpt-4o-mini", DefaultAudioModel: "whisper-1",
	}
	geminiTemplate = ProviderTemplate{
		ID: "gemini", Name: "Gemini", Subtitle: "Google AI",
		BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleReasoningEffort, Region: "international", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "gemini-2.5-flash", DefaultVisionModel: "gemini-2.5-flash",
	}
	openRouterTemplate = ProviderTemplate{
		ID: "openrouter", Name: "OpenRouter", Subtitle: "聚合路由 · 多模型",
		BaseURL: "https://openrouter.ai/api/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleReasoningEffort, Region: "international", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "openai/gpt-4o-mini",
	}
	xaiTemplate = ProviderTemplate{
		ID: "xai", Name: "xAI", Subtitle: "Grok",
		BaseURL: "https://api.x.ai/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleReasoningEffort, Region: "international", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "grok-3-mini", DefaultVisionModel: "grok-2-vision-1212",
	}
	groqTemplate = ProviderTemplate{
		ID: "groq", Name: "Groq", Subtitle: "高速推理 · Llama / Whisper",
		BaseURL: "https://api.groq.com/openai/v1", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleReasoningEffort, Region: "international", DiscoveryStyle: discoveryStandardModels,
		DefaultTextModel: "llama-3.3-70b-versatile", DefaultAudioModel: "whisper-large-v3-turbo",
	}
	customTemplate = ProviderTemplate{
		ID: "custom", Name: "自定义服务商", Subtitle: "标准聊天接口 · 自建服务",
		BaseURL: "", Protocol: protocolStandardChat,
		ThinkingWireStyle: wireStyleEnableThinkingBool, Region: "domestic", DiscoveryStyle: discoveryStandardModels,
		IsCustom: true,
	}
)

var (
	domesticPresetTemplates = []ProviderTemplate{
		deepSeekTemplate, aliyunBailianTemplate, siliconflowTemplate, zhipuGLMTemplate, kimiTemplate, volcengineArkTemplate,
	}
	internationalPresetTemplates = []ProviderTemplate{
		openAITemplate, geminiTemplate, openRouterTemplate, xaiTemplate, groqTemplate,
	}
	allPresetTemplates  = append(append([]ProviderTemplate{}, domesticPresetTemplates...), internationalPresetTemplates...)
	presetTemplatesByID = func() map[string]*ProviderTemplate {
		out := make(map[string]*ProviderTemplate, len(allPresetTemplates))
		for i := range allPresetTemplates {
			out[allPresetTemplates[i].ID] = &allPresetTemplates[i]
		}
		return out
	}()
	allProviderTemplates = func() map[string]*ProviderTemplate {
		out := make(map[string]*ProviderTemplate, len(presetTemplatesByID)+1)
		for k, v := range presetTemplatesByID {
			out[k] = v
		}
		ct := customTemplate
		out[ct.ID] = &ct
		return out
	}()
	urlTemplateHints = []struct {
		fragment string
		template *ProviderTemplate
	}{
		{"deepseek.com", &deepSeekTemplate},
		{"dashscope.aliyuncs.com", &aliyunBailianTemplate},
		{"siliconflow.cn", &siliconflowTemplate},
		{"bigmodel.cn", &zhipuGLMTemplate},
		{"moonshot.cn", &kimiTemplate},
		{"volces.com", &volcengineArkTemplate},
		{"generativelanguage.googleapis.com", &geminiTemplate},
		{"openai.com", &openAITemplate},
		{"openrouter.ai", &openRouterTemplate},
		{"api.x.ai", &xaiTemplate},
		{"://x.ai", &xaiTemplate},
		{".x.ai", &xaiTemplate},
		{"groq.com", &groqTemplate},
	}
)

var (
	excludedBrandRE = regexp.MustCompile(`(?i)open[\s_.\-]*ai|chat[\s_\-]?gpt|\bgpt-([0-9]|oss\b)|whisper-1|anthropic|claude|\bgemini\b|openrouter|\bgrok([-_.\s/0-9]|$)|groq`)
	xaiBrandRE      = regexp.MustCompile(`(?i)(^|[^a-z0-9])x[\s_.\-]*ai($|[^a-z0-9])`)
	excludedHostsRE = regexp.MustCompile(`(?i)` + func() string {
		hosts := []string{
			"api.openai.com", "openai.com", "api.anthropic.com", "anthropic.com",
			"generativelanguage.googleapis.com", "openrouter.ai", "api.openrouter.ai",
			"api.x.ai", "x.ai", "api.groq.com", "groq.com",
		}
		sort.Slice(hosts, func(i, j int) bool { return len(hosts[i]) > len(hosts[j]) })
		quoted := make([]string, len(hosts))
		for i, host := range hosts {
			quoted[i] = regexp.QuoteMeta(host)
		}
		return strings.Join(quoted, "|")
	}())
	excludedHosts = map[string]struct{}{
		"api.openai.com": {}, "openai.com": {}, "api.anthropic.com": {}, "anthropic.com": {},
		"generativelanguage.googleapis.com": {}, "openrouter.ai": {}, "api.openrouter.ai": {},
		"api.x.ai": {}, "x.ai": {}, "api.groq.com": {}, "groq.com": {},
	}
	blockedMetadataHosts = map[string]struct{}{
		"metadata.google.internal": {}, "metadata.goog": {},
	}
	blockedIPNetworks = []*net.IPNet{
		mustCIDR("169.254.0.0/16"), mustCIDR("100.100.100.200/32"), mustCIDR("0.0.0.0/32"),
		mustCIDR("fe80::/10"), mustCIDR("fd00:ec2::254/128"), mustCIDR("::/128"),
	}
	fixedOnThinkingKeywords = []string{"reasoner", "deepseek-r1", "qwq", "-thinking"}
	effortLevelsThinkingRE  = regexp.MustCompile(`(?i)(^|[/:_-])(o1|o3|o4-mini)($|[/:_-])`)
	effortLevelsKeywords    = []string{"gpt-5", "grok-3-mini"}
	toggleThinkingKeywords  = []string{
		"qwen3", "qwen-plus", "qwen-flash", "qwen-max", "deepseek-chat", "deepseek-v3", "deepseek-v4",
		"glm-4.5", "glm-4.6", "glm-4.7", "glm-z1", "kimi-k2", "doubao-seed", "hunyuan-t1", "ernie-x1",
		"gemini-2.5", "claude-3-7", "claude-3.7", "claude-sonnet-4", "claude-opus-4",
	}
	unavailableModelStatuses = map[string]struct{}{
		"offline": {}, "deprecated": {}, "disabled": {}, "inactive": {}, "unavailable": {},
		"deleted": {}, "retired": {}, "sunset": {},
	}
	nonChatModelTypes = map[string]struct{}{
		"embedding": {}, "embeddings": {}, "rerank": {}, "reranker": {}, "moderation": {},
		"image_generation": {}, "text-to-image": {}, "tts": {}, "text-to-speech": {},
		"video": {}, "video_generation": {},
	}
	nonChatModelRE = regexp.MustCompile(`(?i)(^|[-_/.:])(embedding|embed|bge|rerank|reranker|moderation|cogview|wanx|flux|sdxl|stable[-_]?diffusion|tts|text-to-speech|kolors|cogvideo|video-gen)([-_/.:]|$)|embedding|bge-|rerank|moderation|cogview|wanx|stable-diffusion`)
	visionModelRE  = regexp.MustCompile(`(?i)(^|[-_/.])(vl|vision|4v|4\.5v|4\.6v|ocr|omni)([-_/.]|$)|-vl|vl-|vision`)
	speechModelRE  = regexp.MustCompile(`(?i)(^|[-_/.])(asr|stt|sensevoice|paraformer|cosyvoice|voice|whisper)([-_/.]|$)|sensevoice|paraformer|whisper`)
)

func mustCIDR(s string) *net.IPNet {
	_, network, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return network
}

func effectiveDomesticOnly(explicit bool) bool { return explicit }

// getVisiblePresetTemplates 返回合规模式下可见的预设目录。
func getVisiblePresetTemplates(domesticOnly bool) []ProviderTemplate {
	if domesticOnly {
		return append([]ProviderTemplate(nil), domesticPresetTemplates...)
	}
	return append([]ProviderTemplate(nil), allPresetTemplates...)
}

func containsDisallowedBrand(text string, domesticOnly bool) bool {
	if !domesticOnly || strings.TrimSpace(text) == "" {
		return false
	}
	return excludedBrandRE.MatchString(text) || xaiBrandRE.MatchString(text)
}

func isDisallowedEndpoint(baseURL string, domesticOnly bool) bool {
	if !domesticOnly || strings.TrimSpace(baseURL) == "" {
		return false
	}
	trimmed := strings.TrimSpace(baseURL)
	if containsDisallowedBrand(trimmed, true) {
		return true
	}
	raw := trimmed
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for blocked := range excludedHosts {
		if host == blocked || strings.HasSuffix(host, "."+blocked) {
			return true
		}
	}
	return false
}

func isModelAllowed(modelID, displayName string, domesticOnly bool) bool {
	if !effectiveDomesticOnly(domesticOnly) {
		return true
	}
	if containsDisallowedBrand(modelID, true) {
		return false
	}
	if displayName != "" && containsDisallowedBrand(displayName, true) {
		return false
	}
	return true
}

func sanitizeErrorMessage(text string, domesticOnly bool) string {
	if text == "" || !effectiveDomesticOnly(domesticOnly) {
		return text
	}
	cleaned := excludedHostsRE.ReplaceAllString(text, "[upstream]")
	cleaned = excludedBrandRE.ReplaceAllString(cleaned, "[upstream]")
	cleaned = xaiBrandRE.ReplaceAllString(cleaned, "${1}[upstream]${2}")
	return cleaned
}

func redactSecret(text, secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[redacted]")
}

func cleanStr(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func asObjectField(obj *Object, key string) *Object {
	if obj == nil {
		return nil
	}
	raw, ok := obj.Get(key)
	if !ok {
		return nil
	}
	o, _ := raw.(*Object)
	return o
}

func asListField(obj *Object, key string) []any {
	if obj == nil {
		return nil
	}
	raw, ok := obj.Get(key)
	if !ok {
		return nil
	}
	list, _ := raw.([]any)
	return list
}

func fieldBool(obj *Object, key string) bool {
	if obj == nil {
		return false
	}
	v, ok := obj.Get(key)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

func toAIValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := NewObject()
		for k, val := range t {
			out.Set(k, toAIValue(val))
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = toAIValue(val)
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = val
		}
		return out
	default:
		return v
	}
}

func isProviderUnavailable(provider *Object, domesticOnly bool) bool {
	if provider == nil || !effectiveDomesticOnly(domesticOnly) {
		return false
	}
	id := cleanStrField(provider, "id")
	protocol := cleanStrField(provider, "protocol")
	if id == OnDeviceProviderID || protocol == protocolOnDevice {
		return false
	}
	if containsDisallowedBrand(id, true) || containsDisallowedBrand(cleanStrField(provider, "name"), true) ||
		containsDisallowedBrand(cleanStrField(provider, "templateId"), true) ||
		isDisallowedEndpoint(cleanStrField(provider, "baseUrl"), true) {
		return true
	}
	for _, key := range []string{"textModel", "visionModel", "audioModel"} {
		val := cleanStrField(provider, key)
		if val != "" && !isModelAllowed(val, "", true) {
			return true
		}
	}
	for _, entry := range asListField(provider, "savedModels") {
		model, ok := entry.(*Object)
		if !ok {
			continue
		}
		mid := cleanStrField(model, "id")
		dname := cleanStrField(model, "displayName")
		if (mid != "" || dname != "") && !isModelAllowed(mid, dname, true) {
			return true
		}
	}
	return false
}

func cleanStrField(obj *Object, key string) string {
	if obj == nil {
		return ""
	}
	v, _ := obj.Get(key)
	return cleanStr(v)
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	candidates := []net.IP{ip}
	if v4 := ip.To4(); v4 != nil {
		candidates = append(candidates, v4)
	}
	for _, candidate := range candidates {
		for _, network := range blockedIPNetworks {
			if network.Contains(candidate) {
				return true
			}
		}
	}
	return false
}

// ValidateProviderBaseURL 对齐 presets.validate_provider_base_url：
// 拒绝 query/fragment、凭证、参数与云元数据地址，允许回环和常规 LAN。
func ValidateProviderBaseURL(ctx context.Context, baseURL string) (bool, string) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false, "baseUrl is empty"
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || r < 0x20 {
			return false, "baseUrl contains invalid characters"
		}
	}
	if strings.ContainsAny(trimmed, "?#") {
		return false, "baseUrl must not include query or fragment"
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false, "invalid baseUrl"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" || u.Host == "" {
		return false, "invalid baseUrl scheme"
	}
	if u.User != nil || strings.Contains(u.Host, "@") {
		return false, "baseUrl must not include credentials"
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return false, "baseUrl must not include query or fragment"
	}
	if strings.Contains(u.Path, ";") {
		return false, "baseUrl must not include path parameters"
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false, "invalid baseUrl port"
		}
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false, "invalid baseUrl host"
	}
	hostNoZone := strings.Split(host, "%")[0]
	if ip := net.ParseIP(hostNoZone); ip != nil {
		if isBlockedIP(ip) {
			return false, "baseUrl host is not allowed"
		}
		return true, ""
	}
	canonical := strings.TrimSuffix(hostNoZone, ".")
	if canonical == "" {
		return false, "invalid baseUrl host"
	}
	if _, blocked := blockedMetadataHosts[canonical]; blocked {
		return false, "baseUrl host is not allowed"
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, canonical)
	if err != nil {
		return true, ""
	}
	for _, addr := range addrs {
		if isBlockedIP(addr.IP) {
			return false, "baseUrl host is not allowed"
		}
	}
	return true, ""
}

func getTemplate(templateID string) *ProviderTemplate {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return nil
	}
	return allProviderTemplates[templateID]
}

func resolveTemplate(templateID, providerID, baseURL string) *ProviderTemplate {
	if tpl := getTemplate(templateID); tpl != nil {
		return tpl
	}
	if tpl, ok := presetTemplatesByID[strings.TrimSpace(providerID)]; ok {
		return tpl
	}
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	if lowerURL != "" {
		for _, hint := range urlTemplateHints {
			if strings.Contains(lowerURL, hint.fragment) {
				return hint.template
			}
		}
	}
	return nil
}

func resolveProtocol(provider *Object) string {
	if provider == nil {
		return protocolStandardChat
	}
	raw := cleanStrField(provider, "protocol")
	switch raw {
	case protocolStandardChat, protocolZhipu, protocolOnDevice:
		return raw
	}
	if cleanStrField(provider, "id") == OnDeviceProviderID {
		return protocolOnDevice
	}
	if cleanStrField(provider, "id") == "zhipu_glm" ||
		(fieldBool(provider, "isBuiltIn") && strings.Contains(strings.ToLower(cleanStrField(provider, "baseUrl")), "bigmodel.cn")) {
		return protocolZhipu
	}
	return protocolStandardChat
}

func thinkingWireStyleFor(provider *Object) string {
	if provider == nil {
		return wireStyleEnableThinkingBool
	}
	tpl := resolveTemplate(cleanStrField(provider, "templateId"), cleanStrField(provider, "id"), cleanStrField(provider, "baseUrl"))
	if tpl != nil {
		return tpl.ThinkingWireStyle
	}
	if resolveProtocol(provider) == protocolZhipu {
		return wireStyleThinkingObject
	}
	return wireStyleEnableThinkingBool
}

func findSavedModel(provider *Object, modelID string) *Object {
	if provider == nil {
		return nil
	}
	target := strings.TrimSpace(modelID)
	if target == "" {
		return nil
	}
	for _, raw := range asListField(provider, "savedModels") {
		entry, ok := raw.(*Object)
		if ok && strings.TrimSpace(cleanStrField(entry, "id")) == target {
			return entry
		}
	}
	return nil
}

func legacyModelKeyForKind(kind string) string {
	switch kind {
	case "chat", "text":
		return "textModel"
	case "vision":
		return "visionModel"
	case "speech":
		return "audioModel"
	}
	return ""
}

func savedModelSupportsKind(entry *Object, kind string) bool {
	caps := map[string]struct{}{}
	if rawCaps, ok := entry.Get("capabilities"); ok {
		if list, ok := rawCaps.([]any); ok {
			for _, item := range list {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					caps[strings.TrimSpace(s)] = struct{}{}
				}
			}
		}
	}
	if len(caps) == 0 {
		caps["text"] = struct{}{}
	}
	switch kind {
	case "chat", "text":
		_, textOK := caps["text"]
		_, toolsOK := caps["chatTools"]
		return textOK || toolsOK
	case "vision":
		_, ok := caps["vision"]
		return ok
	case "speech":
		_, ok := caps["speech"]
		return ok
	}
	return false
}

func hasSavedModels(provider *Object) bool {
	if provider == nil {
		return false
	}
	for _, raw := range asListField(provider, "savedModels") {
		if entry, ok := raw.(*Object); ok && strings.TrimSpace(cleanStrField(entry, "id")) != "" {
			return true
		}
	}
	return false
}

func providerHasModelForKind(provider *Object, modelID, kind string, domesticOnly bool) bool {
	if provider == nil {
		return false
	}
	target := strings.TrimSpace(modelID)
	if target == "" {
		return false
	}
	if saved := findSavedModel(provider, target); saved != nil {
		dname := cleanStrField(saved, "displayName")
		return isModelAllowed(target, dname, domesticOnly) && savedModelSupportsKind(saved, kind)
	}
	key := legacyModelKeyForKind(kind)
	legacy := cleanStrField(provider, key)
	return legacy == target && isModelAllowed(target, "", domesticOnly)
}

func firstSavedModelForKind(provider *Object, kind string, domesticOnly bool) string {
	if provider == nil {
		return ""
	}
	for _, raw := range asListField(provider, "savedModels") {
		entry, ok := raw.(*Object)
		if !ok {
			continue
		}
		mid := cleanStrField(entry, "id")
		if mid == "" {
			continue
		}
		dname := cleanStrField(entry, "displayName")
		if !isModelAllowed(mid, dname, domesticOnly) {
			continue
		}
		if savedModelSupportsKind(entry, kind) {
			return mid
		}
	}
	return ""
}

func resolveModelForKind(provider *Object, kind, preferredModelID string, domesticOnly bool) string {
	if provider == nil {
		return ""
	}
	legacyKey := legacyModelKeyForKind(kind)
	legacy := cleanStrField(provider, legacyKey)
	preferred := strings.TrimSpace(preferredModelID)
	if preferred != "" {
		if providerHasModelForKind(provider, preferred, kind, domesticOnly) {
			return preferred
		}
		if !hasSavedModels(provider) && legacy == "" {
			return preferred
		}
	}
	if legacy != "" {
		savedLegacy := findSavedModel(provider, legacy)
		if savedLegacy == nil || savedModelSupportsKind(savedLegacy, kind) {
			return legacy
		}
	}
	return firstSavedModelForKind(provider, kind, domesticOnly)
}

func normalizeEfforts(raw any) []string {
	var list []any
	switch v := raw.(type) {
	case []any:
		list = v
	case []string:
		for _, item := range v {
			list = append(list, item)
		}
	default:
		return nil
	}
	out := make([]string, 0, len(list))
	seen := map[string]struct{}{}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(s))
		if _, valid := validThinkingEfforts[value]; valid {
			if _, dup := seen[value]; !dup {
				seen[value] = struct{}{}
				out = append(out, value)
			}
		}
	}
	return out
}

// InferThinkingControl 根据 savedModels 或模型 ID 推导思考控制能力与档位。
func InferThinkingControl(provider *Object, modelID string) (string, []string) {
	if provider != nil {
		if cleanStrField(provider, "id") == OnDeviceProviderID || resolveProtocol(provider) == protocolOnDevice {
			return thinkingControlUnsupported, nil
		}
		if saved := findSavedModel(provider, modelID); saved != nil {
			ctrl := cleanStrField(saved, "thinkingControl")
			if _, valid := validThinkingControls[ctrl]; valid && ctrl != thinkingControlUnknown {
				return ctrl, normalizeEfforts(mustGet(saved, "supportedEfforts"))
			}
		}
	}
	lower := strings.ToLower(strings.TrimSpace(modelID))
	if lower == "" {
		return thinkingControlUnsupported, nil
	}
	for _, keyword := range fixedOnThinkingKeywords {
		if strings.Contains(lower, keyword) {
			return thinkingControlFixedOn, nil
		}
	}
	if effortLevelsThinkingRE.MatchString(lower) || containsAny(lower, effortLevelsKeywords) {
		return thinkingControlEffortLevels, []string{"low", "high"}
	}
	if containsAny(lower, toggleThinkingKeywords) {
		return thinkingControlToggle, nil
	}
	return thinkingControlUnsupported, nil
}

func mustGet(obj *Object, key string) any {
	v, _ := obj.Get(key)
	return v
}

func containsAny(text string, tokens []string) bool {
	for _, token := range tokens {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

// ThinkingParamsOptions 是 buildThinkingParams 的输入，对齐上游同名参数集合。
type ThinkingParamsOptions struct {
	Provider              *Object
	ModelID               string
	Mode                  string
	Effort                string
	ThinkingControl       string
	SupportedEfforts      []string
	ThinkingWireStyle     string
	IsKnownPreset         *bool
	ExplicitlyUnsupported *bool
	Protocol              string
}

// BuildThinkingParams 对齐 presets.build_thinking_params。
func BuildThinkingParams(opts ThinkingParamsOptions) map[string]any {
	if opts.Mode != "off" && opts.Mode != "on" {
		return nil
	}
	protocol := opts.Protocol
	if protocol == "" {
		if opts.Provider != nil {
			protocol = resolveProtocol(opts.Provider)
		} else {
			protocol = protocolStandardChat
		}
	}
	if protocol == protocolOnDevice || (opts.Provider != nil && cleanStrField(opts.Provider, "id") == OnDeviceProviderID) {
		return nil
	}
	control := opts.ThinkingControl
	if control == "" || control == thinkingControlUnknown {
		control, _ = InferThinkingControl(opts.Provider, opts.ModelID)
	}
	if control == thinkingControlFixedOn {
		return nil
	}
	knownPreset := false
	if opts.IsKnownPreset != nil {
		knownPreset = *opts.IsKnownPreset
	} else if opts.Provider != nil {
		tpl := resolveTemplate(cleanStrField(opts.Provider, "templateId"), cleanStrField(opts.Provider, "id"), cleanStrField(opts.Provider, "baseUrl"))
		knownPreset = tpl != nil && !tpl.IsCustom
	}
	explicitUnsupported := false
	if opts.ExplicitlyUnsupported != nil {
		explicitUnsupported = *opts.ExplicitlyUnsupported
	} else if opts.Provider != nil {
		if saved := findSavedModel(opts.Provider, opts.ModelID); saved != nil {
			explicitUnsupported = cleanStrField(saved, "thinkingControl") == thinkingControlUnsupported
		}
	}
	if control == thinkingControlUnsupported && (knownPreset || explicitUnsupported) {
		return nil
	}
	wireStyle := opts.ThinkingWireStyle
	if wireStyle == "" {
		wireStyle = thinkingWireStyleFor(opts.Provider)
	}
	if _, ok := validThinkingWireStyles[wireStyle]; !ok {
		wireStyle = wireStyleEnableThinkingBool
	}
	if wireStyle == wireStyleNone {
		return nil
	}
	effortWire := "high"
	if strings.ToLower(strings.TrimSpace(opts.Effort)) == "low" {
		effortWire = "low"
	}
	switch wireStyle {
	case wireStyleThinkingObject:
		params := map[string]any{
			"thinking": map[string]any{"type": map[bool]string{true: "enabled", false: "disabled"}[opts.Mode == "on"]},
		}
		if opts.Mode == "on" && control == thinkingControlEffortLevels {
			params["reasoning_effort"] = effortWire
		}
		return params
	case wireStyleEnableThinkingBool:
		params := map[string]any{"enable_thinking": opts.Mode == "on"}
		if opts.Mode == "on" && control == thinkingControlEffortLevels {
			params["reasoning_effort"] = effortWire
		}
		return params
	case wireStyleReasoningEffort:
		if opts.Mode == "on" {
			return map[string]any{"reasoning_effort": effortWire}
		}
		return map[string]any{"reasoning_effort": "none"}
	}
	return nil
}

func firstNonEmptyStr(values ...any) string {
	for _, value := range values {
		if s, ok := value.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func firstNonEmptyValue(values []any) any {
	for _, value := range values {
		switch t := value.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return strings.TrimSpace(t)
			}
		case int64:
			return t
		}
	}
	return nil
}

func isMarkedUnavailable(meta *Object) bool {
	status := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(mustGet(meta, "status"), mustGet(meta, "state"))))
	if status != "" {
		if _, blocked := unavailableModelStatuses[status]; blocked {
			return true
		}
	}
	return hasTrueField(meta, "deprecated") || hasTrueField(meta, "is_deprecated") ||
		hasFalseField(meta, "available") || hasFalseField(meta, "enabled")
}

func hasTrueField(obj *Object, key string) bool {
	v, ok := obj.Get(key)
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func hasFalseField(obj *Object, key string) bool {
	v, ok := obj.Get(key)
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && !b
}

func parseThinkingControlToken(raw any) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "fixed", "always", "required", "fixedon", "fixed_on":
		return thinkingControlFixedOn
	case "effortlevels", "effort_levels", "efforts":
		return thinkingControlEffortLevels
	case "toggle", "optional", "enabled", "supported", "true":
		return thinkingControlToggle
	case "unsupported", "disabled", "false", "none":
		return thinkingControlUnsupported
	case "unknown":
		return thinkingControlUnknown
	}
	return ""
}

// NormalizeDiscoveredModel 对齐 presets.normalize_discovered_model。
func NormalizeDiscoveredModel(rawItem any, templateID, baseURL string, domesticOnly bool) map[string]any {
	var meta *Object
	var modelID, displayName string
	switch item := rawItem.(type) {
	case string:
		modelID = strings.TrimSpace(item)
		if modelID == "" {
			return nil
		}
		displayName = modelID
		meta = NewObject()
	case map[string]any:
		converted := toAIValue(item).(*Object)
		return NormalizeDiscoveredModel(converted, templateID, baseURL, domesticOnly)
	case *Object:
		meta = item
		modelID = firstNonEmptyStr(mustGet(meta, "id"), mustGet(meta, "model"), mustGet(meta, "model_id"), mustGet(meta, "name"))
		if modelID == "" || isMarkedUnavailable(meta) {
			return nil
		}
		displayName = firstNonEmptyStr(mustGet(meta, "display_name"), mustGet(meta, "displayName"), mustGet(meta, "name"), mustGet(meta, "title"))
		if displayName == "" {
			displayName = modelID
		}
	default:
		return nil
	}

	if !isModelAllowed(modelID, displayName, domesticOnly) {
		return nil
	}
	rawType := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(mustGet(meta, "type"), mustGet(meta, "sub_type"))))
	if _, blocked := nonChatModelTypes[rawType]; blocked {
		return nil
	}
	lowerID := strings.ToLower(modelID)
	lowerName := strings.ToLower(displayName)
	if nonChatModelRE.MatchString(lowerID) || nonChatModelRE.MatchString(lowerName) {
		return nil
	}

	explicitText := false
	explicitVision := false
	explicitSpeech := false
	explicitTools := false
	var explicitThinking *bool
	explicitThinkingControl := ""
	inspectToken := func(token string) {
		t := strings.ToLower(strings.TrimSpace(token))
		if t == "" {
			return
		}
		switch {
		case t == "text" || t == "chat" || t == "completion":
			explicitText = true
		case strings.Contains(t, "vision") || t == "image" || t == "image_input" || t == "multimodal":
			explicitVision = true
		case strings.Contains(t, "speech") || strings.Contains(t, "audio") || t == "asr" || t == "stt" || t == "transcription":
			explicitSpeech = true
		case strings.Contains(t, "tool") || strings.Contains(t, "function") || t == "chattools":
			explicitTools = true
		case strings.Contains(t, "think") || strings.Contains(t, "reason"):
			v := true
			explicitThinking = &v
		}
	}
	switch caps := mustGet(meta, "capabilities").(type) {
	case []any:
		for _, raw := range caps {
			if s, ok := raw.(string); ok {
				inspectToken(s)
			}
		}
	case *Object:
		for _, key := range caps.Keys {
			k := strings.ToLower(key)
			val, _ := caps.Get(key)
			if b, ok := val.(bool); ok {
				if b {
					inspectToken(k)
				} else if strings.Contains(k, "think") || strings.Contains(k, "reason") {
					v := false
					explicitThinking = &v
				}
			}
		}
	}
	for _, raw := range append(asListField(meta, "modalities"), asListField(meta, "input_modalities")...) {
		if s, ok := raw.(string); ok {
			inspectToken(s)
		}
	}
	if rawType != "" {
		inspectToken(rawType)
	}
	if hasTrueField(meta, "supports_vision") {
		explicitVision = true
	}
	if hasTrueField(meta, "supports_function_calling") || hasTrueField(meta, "supports_tools") {
		explicitTools = true
	}
	if hasTrueField(meta, "supports_audio") {
		explicitSpeech = true
	}

	var parsedEfforts []string
	for _, key := range []string{"supported_reasoning_efforts", "reasoning_efforts", "thinking_efforts", "supportedEfforts"} {
		if efforts := normalizeEfforts(mustGet(meta, key)); len(efforts) > 0 {
			parsedEfforts = efforts
			break
		}
	}
	if ctrl := parseThinkingControlToken(firstNonEmptyStr(mustGet(meta, "thinking_control"), mustGet(meta, "thinkingControl"))); ctrl != "" && ctrl != thinkingControlUnknown {
		explicitThinkingControl = ctrl
	}
	for _, key := range []string{"thinking", "supports_thinking", "support_thinking", "reasoning"} {
		raw, ok := meta.Get(key)
		if !ok {
			continue
		}
		switch val := raw.(type) {
		case bool:
			v := val
			explicitThinking = &v
		case string:
			tokenCtrl := parseThinkingControlToken(val)
			switch tokenCtrl {
			case thinkingControlFixedOn:
				v := true
				explicitThinking = &v
				if explicitThinkingControl == "" {
					explicitThinkingControl = thinkingControlFixedOn
				}
			case thinkingControlToggle, thinkingControlEffortLevels:
				v := true
				explicitThinking = &v
				if tokenCtrl == thinkingControlEffortLevels && explicitThinkingControl == "" {
					explicitThinkingControl = thinkingControlEffortLevels
				}
			case thinkingControlUnsupported:
				v := false
				explicitThinking = &v
			}
		case *Object:
			if len(parsedEfforts) == 0 {
				for _, nestedKey := range []string{"efforts", "supported_efforts", "reasoning_efforts"} {
					if nested := normalizeEfforts(mustGet(val, nestedKey)); len(nested) > 0 {
						parsedEfforts = nested
						break
					}
				}
			}
			modeCtrl := parseThinkingControlToken(firstNonEmptyStr(mustGet(val, "mode"), mustGet(val, "type")))
			supported, hasSupported := val.Get("supported")
			sup, _ := supported.(bool)
			switch {
			case modeCtrl == thinkingControlFixedOn:
				v := true
				explicitThinking = &v
				if explicitThinkingControl == "" {
					explicitThinkingControl = thinkingControlFixedOn
				}
			case hasSupported && sup || modeCtrl == thinkingControlToggle || modeCtrl == thinkingControlEffortLevels:
				v := true
				explicitThinking = &v
				if modeCtrl == thinkingControlEffortLevels && explicitThinkingControl == "" {
					explicitThinkingControl = thinkingControlEffortLevels
				}
			case hasSupported && !sup || modeCtrl == thinkingControlUnsupported:
				v := false
				explicitThinking = &v
			}
		}
	}

	isVision := explicitVision || visionModelRE.MatchString(lowerID) || visionModelRE.MatchString(lowerName)
	isSpeech := explicitSpeech || speechModelRE.MatchString(lowerID) || speechModelRE.MatchString(lowerName)
	caps := map[string]struct{}{}
	if isVision {
		caps["vision"] = struct{}{}
	}
	if isSpeech {
		caps["speech"] = struct{}{}
	}
	if explicitTools {
		caps["chatTools"] = struct{}{}
		caps["text"] = struct{}{}
	}
	if explicitText || (!isVision && !isSpeech) {
		caps["text"] = struct{}{}
	}
	providerStub := NewObject()
	if templateID != "" {
		providerStub.Set("templateId", templateID)
	}
	providerStub.Set("baseUrl", baseURL)
	thinkingControl, inferredEfforts := InferThinkingControl(providerStub, modelID)
	supportedEfforts := append([]string{}, inferredEfforts...)
	if len(parsedEfforts) > 0 {
		thinkingControl = thinkingControlEffortLevels
		supportedEfforts = parsedEfforts
	} else if explicitThinkingControl != "" {
		thinkingControl = explicitThinkingControl
	} else if explicitThinking != nil && *explicitThinking && thinkingControl == thinkingControlUnsupported {
		thinkingControl = thinkingControlToggle
	} else if explicitThinking != nil && !*explicitThinking {
		thinkingControl = thinkingControlUnsupported
	}
	if thinkingControl == thinkingControlToggle || thinkingControl == thinkingControlEffortLevels || thinkingControl == thinkingControlFixedOn {
		caps["thinking"] = struct{}{}
	}
	orderedCaps := make([]string, 0, len(caps))
	for _, capName := range []string{"text", "chatTools", "vision", "speech", "thinking"} {
		if _, ok := caps[capName]; ok {
			orderedCaps = append(orderedCaps, capName)
		}
	}
	return map[string]any{
		"id":               modelID,
		"displayName":      displayName,
		"capabilities":     orderedCaps,
		"thinkingControl":  thinkingControl,
		"supportedEfforts": supportedEfforts,
		"verified":         false,
	}
}

func boolPtr(v bool) *bool { return &v }

func strPtr(v string) *string { return &v }
