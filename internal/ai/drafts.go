package ai

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

var isoCurrencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

// Draft 是 _normalize_drafts 的输出项（字段顺序与上游 dict 插入顺序一致）。
type Draft struct {
	Type            string
	Amount          float64
	Currency        string
	HappenedAt      any
	CategoryName    string
	AccountName     string
	FromAccountName *string
	ToAccountName   *string
	Note            string
	Tags            []string
	Confidence      string
}

// MarshalJSON 保持固定键序与 Python 风格浮点/空值序列化。
func (d Draft) MarshalJSON() ([]byte, error) {
	o := NewObject()
	o.Set("type", d.Type)
	o.Set("amount", d.Amount)
	o.Set("currency", d.Currency)
	o.Set("happened_at", d.HappenedAt)
	o.Set("category_name", d.CategoryName)
	o.Set("account_name", d.AccountName)
	if d.FromAccountName == nil {
		o.Set("from_account_name", nil)
	} else {
		o.Set("from_account_name", *d.FromAccountName)
	}
	if d.ToAccountName == nil {
		o.Set("to_account_name", nil)
	} else {
		o.Set("to_account_name", *d.ToAccountName)
	}
	o.Set("note", d.Note)
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	o.Set("tags", tags)
	o.Set("confidence", d.Confidence)
	return DumpPythonJSON(o, false)
}

// NormCurrency 对齐 _norm_currency：不做别名映射，仅裸 `$` → USD + 三位 ISO 大写码。
func NormCurrency(raw any) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	code := strings.ToUpper(strings.TrimSpace(s))
	if code == "$" {
		return "USD"
	}
	if isoCurrencyRe.MatchString(code) {
		return code
	}
	return ""
}

func asObject(v any) (*Object, bool) {
	switch t := v.(type) {
	case *Object:
		return t, t != nil
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		o := NewObject()
		for _, k := range keys {
			o.Set(k, t[k])
		}
		return o, true
	default:
		return nil, false
	}
}

func isUnhashable(v any) bool {
	switch v.(type) {
	case *Object, map[string]any, []any, []string:
		return true
	default:
		return false
	}
}

func dictGet(obj *Object, key string) (any, bool) {
	if obj == nil {
		return nil, false
	}
	return obj.Get(key)
}

func amountIsNumeric(v any) bool {
	switch v.(type) {
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return true
	default:
		return false
	}
}

func amountToFloat(v any) float64 {
	switch t := v.(type) {
	case bool:
		if t {
			return 1
		}
		return 0
	case int:
		return float64(t)
	case int8:
		return float64(t)
	case int16:
		return float64(t)
	case int32:
		return float64(t)
	case int64:
		return float64(t)
	case uint:
		return float64(t)
	case uint8:
		return float64(t)
	case uint16:
		return float64(t)
	case uint32:
		return float64(t)
	case uint64:
		return float64(t)
	case float32:
		return float64(t)
	case float64:
		return t
	case json.Number:
		f, _ := t.Float64()
		return f
	default:
		return 0
	}
}

// NormalizeDrafts 对齐 parse_tx_image._normalize_drafts。
// 返回 *SchemaInvalidError（422）或 *InternalError（上游未捕获的 AttributeError/TypeError → 500）。
func NormalizeDrafts(result any) ([]Draft, error) {
	obj, ok := asObject(result)
	if !ok {
		return nil, &SchemaInvalidError{Message: fmt.Sprintf(
			"expected JSON object with `tx_drafts` key, got %s", pythonTypeName(result))}
	}
	rawDrafts, has := obj.Get("tx_drafts")
	draftList, listOK := rawDrafts.([]any)
	if !has || !listOK {
		keys := obj.Keys
		if len(keys) > 5 {
			keys = keys[:5]
		}
		pyKeys := make([]any, len(keys))
		for i, k := range keys {
			pyKeys[i] = k
		}
		return nil, &SchemaInvalidError{Message: fmt.Sprintf(
			"`tx_drafts` missing or not array; top-level keys present: %s", pythonRepr(pyKeys))}
	}
	out := make([]Draft, 0, len(draftList))
	for _, item := range draftList {
		d, ok := asObject(item)
		if !ok {
			continue
		}
		rawAmount, exists := d.Get("amount")
		if !exists || !amountIsNumeric(rawAmount) {
			continue
		}
		typeRaw, exists := d.Get("type")
		if !exists {
			typeRaw = "expense"
		}
		if isUnhashable(typeRaw) {
			return nil, &InternalError{Message: fmt.Sprintf("unhashable type: '%s'", pythonTypeName(typeRaw))}
		}
		txType := "expense"
		if s, ok := typeRaw.(string); ok && (s == "expense" || s == "income" || s == "transfer") {
			txType = s
		}

		happenedRaw, _ := d.Get("happened_at")
		happenedAt := any("")
		if truthy(happenedRaw) {
			happenedAt = happenedRaw
		}

		categoryPtr, err := draftStringField(d, "category_name", false)
		if err != nil {
			return nil, err
		}
		accountPtr, err := draftStringField(d, "account_name", false)
		if err != nil {
			return nil, err
		}
		fromAccount, err := draftStringField(d, "from_account_name", true)
		if err != nil {
			return nil, err
		}
		toAccount, err := draftStringField(d, "to_account_name", true)
		if err != nil {
			return nil, err
		}
		notePtr, err := draftStringField(d, "note", false)
		if err != nil {
			return nil, err
		}

		tagsRaw, _ := d.Get("tags")
		tags := make([]string, 0)
		if truthy(tagsRaw) {
			switch t := tagsRaw.(type) {
			case []any:
				for _, elem := range t {
					if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
						tags = append(tags, s)
					}
				}
			case string:
				// Python 对 str 迭代得到单字符。
				for _, r := range t {
					s := string(r)
					if strings.TrimSpace(s) != "" {
						tags = append(tags, s)
					}
				}
			case *Object:
				for _, key := range t.Keys {
					if strings.TrimSpace(key) != "" {
						tags = append(tags, key)
					}
				}
			case map[string]any:
				keys := make([]string, 0, len(t))
				for k := range t {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, key := range keys {
					if strings.TrimSpace(key) != "" {
						tags = append(tags, key)
					}
				}
			default:
				return nil, &InternalError{Message: fmt.Sprintf("'%s' object is not iterable", pythonTypeName(tagsRaw))}
			}
		}

		confidenceRaw, _ := d.Get("confidence")
		if isUnhashable(confidenceRaw) {
			return nil, &InternalError{Message: fmt.Sprintf("unhashable type: '%s'", pythonTypeName(confidenceRaw))}
		}
		confidence := "medium"
		if s, ok := confidenceRaw.(string); ok && (s == "high" || s == "medium" || s == "low") {
			confidence = s
		}

		currencyRaw, _ := d.Get("currency")
		out = append(out, Draft{
			Type:            txType,
			Amount:          math.Abs(amountToFloat(rawAmount)),
			Currency:        NormCurrency(currencyRaw),
			HappenedAt:      happenedAt,
			CategoryName:    derefString(categoryPtr),
			AccountName:     derefString(accountPtr),
			FromAccountName: fromAccount,
			ToAccountName:   toAccount,
			Note:            derefString(notePtr),
			Tags:            tags,
			Confidence:      confidence,
		})
	}
	return out, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// draftStringField 对齐 (d.get(key) or "").strip()；optional=true 时空串转 nil（or None）。
func draftStringField(d *Object, key string, optional bool) (*string, error) {
	raw, _ := d.Get(key)
	if !truthy(raw) {
		if optional {
			return nil, nil
		}
		empty := ""
		return &empty, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, &InternalError{Message: fmt.Sprintf("'%s' object has no attribute 'strip'", pythonTypeName(raw))}
	}
	trimmed := strings.TrimSpace(s)
	if optional {
		if trimmed == "" {
			return nil, nil
		}
		return &trimmed, nil
	}
	return &trimmed, nil
}

// RawJSONDump 对齐 json.dumps(result, ensure_ascii=False)（SchemaInvalid 的 raw 字段来源）。
func RawJSONDump(result any) string {
	raw, err := DumpPythonJSON(result, false)
	if err != nil {
		return ""
	}
	return string(raw)
}
