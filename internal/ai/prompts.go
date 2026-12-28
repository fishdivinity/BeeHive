package ai

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/ragdocs"
)

// ContentPart 是 OpenAI vision content 数组的一项。
type ContentPart struct {
	Type     string
	Text     string
	ImageURL string
}

func (p ContentPart) toObject() *Object {
	o := NewObject()
	o.Set("type", p.Type)
	switch p.Type {
	case "image_url":
		o.Set("image_url", NewObject().Set("url", p.ImageURL))
	default:
		o.Set("text", p.Text)
	}
	return o
}

// MarshalJSON 保持上游 content part 的键形状。
func (p ContentPart) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.toObject())
}

// ChatMessage 是 /chat/completions messages 的一项。
// Content 是 string（普通文本）或 []ContentPart（vision）。
type ChatMessage struct {
	Role    string
	Content any
}

func (m ChatMessage) toObject() *Object {
	return NewObject().Set("role", m.Role).Set("content", m.Content)
}

// MarshalJSON 保持 role/content 两个键。
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.toObject())
}

// AccountHint 是给 prompt 的账户候选（Currency 空串表示上游 None）。
type AccountHint struct {
	Name     string
	Currency string
}

// BuildAskMessages 对齐 prompts.build_ask_messages。
func BuildAskMessages(query string, chunks []ragdocs.RetrievedChunk, lang string) []ChatMessage {
	isZh := strings.HasPrefix(lang, "zh")
	system := _SYSTEM_EN
	if isZh {
		system = _SYSTEM_ZH
	}
	parts := make([]string, 0, len(chunks))
	for i, c := range chunks {
		header := fmt.Sprintf("### [%d] %s", i+1, c.Chunk.DocTitle)
		if c.Chunk.Section != "" {
			header += " — " + c.Chunk.Section
		}
		parts = append(parts, header+"\n"+strings.TrimSpace(c.Chunk.Content))
	}
	docsBlock := "(no relevant docs found)"
	if isZh {
		docsBlock = "(没找到相关文档)"
	}
	if len(parts) > 0 {
		docsBlock = strings.Join(parts, "\n\n")
	}
	var userContent string
	if isZh {
		userContent = fmt.Sprintf("## 相关文档\n\n%s\n\n## 用户问题\n\n%s", docsBlock, query)
	} else {
		userContent = fmt.Sprintf("## Relevant Docs\n\n%s\n\n## User Question\n\n%s", docsBlock, query)
	}
	return []ChatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: userContent},
	}
}

// FormatCategoriesHint 对齐 prompts._format_categories_hint。
func FormatCategoriesHint(categories []string) string {
	filtered := make([]string, 0, len(categories))
	for _, c := range categories {
		if c != "" {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return "(none — leave category_name empty for user to pick)"
	}
	return strings.Join(filtered, ", ")
}

// FormatAccountsHint 对齐 prompts._format_accounts_hint：仅外币账户标注币种。
func FormatAccountsHint(accounts []AccountHint, ledgerCurrency string) string {
	if len(accounts) == 0 {
		return "(none — leave account_name empty for user to pick)"
	}
	base := strings.ToUpper(strings.TrimSpace(ledgerCurrency))
	parts := make([]string, 0, len(accounts))
	for _, a := range accounts {
		if a.Name == "" {
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(a.Currency))
		if code != "" && code != base {
			parts = append(parts, fmt.Sprintf("%s(%s)", a.Name, code))
		} else {
			parts = append(parts, a.Name)
		}
	}
	return strings.Join(parts, ", ")
}

// FormatCurrencyHint 对齐 prompts._format_currency_hint。
func FormatCurrencyHint(accounts []AccountHint, ledgerCurrency string, isZh bool) string {
	base := "CNY"
	if ledgerCurrency != "" {
		// Python 真值判断后再 strip().upper()：空白串会得到 ""。
		base = strings.ToUpper(strings.TrimSpace(ledgerCurrency))
	}
	seen := map[string]struct{}{}
	for _, a := range accounts {
		raw := strings.TrimSpace(a.Currency)
		if raw == "" {
			continue
		}
		code := strings.ToUpper(raw)
		if code == base || code == "" {
			continue
		}
		seen[code] = struct{}{}
	}
	others := make([]string, 0, len(seen))
	for code := range seen {
		others = append(others, code)
	}
	sort.Strings(others)
	if isZh {
		line := "账本主币种:" + base
		if len(others) > 0 {
			line += ";账本内已有外币账户:" + strings.Join(others, "、")
		}
		return line
	}
	line := "Ledger base currency: " + base
	if len(others) > 0 {
		line += "; foreign-currency accounts present: " + strings.Join(others, ", ")
	}
	return line
}

func promptIsZh(locale string) bool {
	if locale == "" {
		locale = "zh"
	}
	return strings.HasPrefix(strings.ToLower(locale), "zh")
}

// pythonFormat 模拟 Python str.format 对命名占位符的行为：
// `{{`/`}}` 转义成字面花括号；未知占位符 / 畸形括号返回错误（上游未捕获 → 500）。
func pythonFormat(tmpl string, values map[string]string) (string, error) {
	runes := []rune(tmpl)
	var b strings.Builder
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '{':
			if i+1 < len(runes) && runes[i+1] == '{' {
				b.WriteRune('{')
				i++
				continue
			}
			j := i + 1
			for j < len(runes) && runes[j] != '}' {
				j++
			}
			if j >= len(runes) {
				return "", fmt.Errorf("Single '{' encountered in format string")
			}
			field := string(runes[i+1 : j])
			if field == "" {
				return "", fmt.Errorf("Replacement index 0 out of range for positional args tuple")
			}
			val, ok := values[field]
			if !ok {
				return "", fmt.Errorf("%s", pythonRepr(field))
			}
			b.WriteString(val)
			i = j
		case '}':
			if i+1 < len(runes) && runes[i+1] == '}' {
				b.WriteRune('}')
				i++
				continue
			}
			return "", fmt.Errorf("Single '}' encountered in format string")
		default:
			b.WriteRune(runes[i])
		}
	}
	return b.String(), nil
}

func formatPromptNow(now time.Time) string {
	return now.Format("2006-01-02T15:04:05-07:00")
}

// BuildParseTxImageMessages 对齐 prompts.build_parse_tx_image_messages。
func BuildParseTxImageMessages(
	categories []string,
	accounts []AccountHint,
	ledgerCurrency string,
	now time.Time,
	locale string,
	imageDataURL string,
	customPromptTemplate *string,
) ([]ChatMessage, error) {
	isZh := promptIsZh(locale)
	template := _PARSE_TX_IMAGE_EN
	if isZh {
		template = _PARSE_TX_IMAGE_ZH
	}
	if customPromptTemplate != nil && *customPromptTemplate != "" {
		template = *customPromptTemplate
	}
	schema := _TX_DRAFTS_SCHEMA_EN
	if isZh {
		schema = _TX_DRAFTS_SCHEMA_ZH
	}
	prompt, err := pythonFormat(template, map[string]string{
		"NOW":           formatPromptNow(now),
		"CATEGORIES":    FormatCategoriesHint(categories),
		"ACCOUNTS":      FormatAccountsHint(accounts, ledgerCurrency),
		"CURRENCY_HINT": FormatCurrencyHint(accounts, ledgerCurrency, isZh),
		"SCHEMA":        schema,
	})
	if err != nil {
		return nil, err
	}
	return []ChatMessage{{
		Role: "user",
		Content: []ContentPart{
			{Type: "image_url", ImageURL: imageDataURL},
			{Type: "text", Text: prompt},
		},
	}}, nil
}

// BuildParseTxTextMessages 对齐 prompts.build_parse_tx_text_messages。
func BuildParseTxTextMessages(
	text string,
	categories []string,
	accounts []AccountHint,
	ledgerCurrency string,
	now time.Time,
	locale string,
	customPromptTemplate *string,
) ([]ChatMessage, error) {
	isZh := promptIsZh(locale)
	template := _PARSE_TX_TEXT_EN
	if isZh {
		template = _PARSE_TX_TEXT_ZH
	}
	if customPromptTemplate != nil && *customPromptTemplate != "" {
		template = *customPromptTemplate
	}
	schema := _TX_DRAFTS_SCHEMA_EN
	if isZh {
		schema = _TX_DRAFTS_SCHEMA_ZH
	}
	prompt, err := pythonFormat(template, map[string]string{
		"NOW":           formatPromptNow(now),
		"CATEGORIES":    FormatCategoriesHint(categories),
		"ACCOUNTS":      FormatAccountsHint(accounts, ledgerCurrency),
		"CURRENCY_HINT": FormatCurrencyHint(accounts, ledgerCurrency, isZh),
		"TEXT":          text,
		"SCHEMA":        schema,
	})
	if err != nil {
		return nil, err
	}
	return []ChatMessage{{Role: "user", Content: prompt}}, nil
}
