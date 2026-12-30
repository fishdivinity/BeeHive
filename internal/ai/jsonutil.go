package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// Object 是保留插入顺序的 JSON 对象（对齐 Python dict 语义）。
// LLM 输出与 provider 请求体都靠它保持键序与中文错误文案里的键列表顺序。
type Object struct {
	Keys   []string
	Values map[string]any
}

// NewObject 构造空有序对象。
func NewObject() *Object {
	return &Object{Values: map[string]any{}}
}

// Set 写入键值；已存在的键保持原位置（与 Python dict 赋值一致）。
func (o *Object) Set(key string, value any) *Object {
	if o.Values == nil {
		o.Values = map[string]any{}
	}
	if _, exists := o.Values[key]; !exists {
		o.Keys = append(o.Keys, key)
	}
	o.Values[key] = value
	return o
}

// Get 读取键；不存在返回 (nil,false)。
func (o *Object) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.Values[key]
	return v, ok
}

// Has 判断键是否存在。
func (o *Object) Has(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.Values[key]
	return ok
}

// Clone 浅拷贝（顺序保留）。
func (o *Object) Clone() *Object {
	if o == nil {
		return NewObject()
	}
	cp := &Object{Keys: append([]string(nil), o.Keys...), Values: make(map[string]any, len(o.Values))}
	maps.Copy(cp.Values, o.Values)
	return cp
}

// Without 返回去掉指定键的新对象（顺序保留）。
func (o *Object) Without(key string) *Object {
	cp := NewObject()
	if o == nil {
		return cp
	}
	for _, k := range o.Keys {
		if k == key {
			continue
		}
		cp.Set(k, o.Values[k])
	}
	return cp
}

// MarshalJSON 让有序对象作为 HTTP 请求体时保持键序（compact）。
func (o *Object) MarshalJSON() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.Keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		vb, err := json.Marshal(o.Values[k])
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ParseJSONValue 解析 JSON 并保留对象键序与 Python 数值类型（int/bool/float）。
func ParseJSONValue(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	value, err := parseJSONToken(dec)
	if err != nil {
		return nil, err
	}
	// Python json.loads 拒绝尾随内容。
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("extra data")
		}
		return nil, err
	}
	return value, nil
}

func parseJSONToken(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return parseJSONAfterToken(dec, tok)
}

func parseJSONAfterToken(dec *json.Decoder, tok json.Token) (any, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := NewObject()
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("JSON object key is not a string")
				}
				val, err := parseJSONToken(dec)
				if err != nil {
					return nil, err
				}
				obj.Set(key, val)
			}
			if _, err := dec.Token(); err != nil { // 读取并丢弃 '}'
				return nil, err
			}
			return obj, nil
		case '[':
			arr := make([]any, 0)
			for dec.More() {
				val, err := parseJSONToken(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			if _, err := dec.Token(); err != nil { // 读取并丢弃 ']'
				return nil, err
			}
			return arr, nil
		default:
			return nil, fmt.Errorf("unexpected JSON delimiter %v", t)
		}
	case json.Number:
		s := t.String()
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, err
			}
			return f, nil
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, err
		}
		return f, nil
	default:
		return tok, nil
	}
}

// truthy 对齐 Python if x 的真值判断。
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	case float32:
		return t != 0
	case json.Number:
		f, err := t.Float64()
		return err == nil && f != 0
	case []any:
		return len(t) > 0
	case []string:
		return len(t) > 0
	case *Object:
		return t != nil && len(t.Keys) > 0
	case map[string]any:
		return len(t) > 0
	default:
		rv := reflect.ValueOf(v)
		kind := rv.Kind()
		if kind == reflect.Slice || kind == reflect.Array || kind == reflect.Map || kind == reflect.String {
			return rv.Len() > 0
		}
		return true
	}
}

// pythonTypeName 对齐 Python type(x).__name__。
func pythonTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return "int"
	case float32, float64:
		return "float"
	case []any, []string:
		return "list"
	case *Object, map[string]any:
		return "dict"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// pythonRepr 覆盖错误文案里用到的 Python repr 子集。
func pythonRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return pythonStrRepr(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return pythonFloatRepr(t)
	case json.Number:
		return t.String()
	case []any:
		parts := make([]string, len(t))
		for i, item := range t {
			parts[i] = pythonRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(t))
		for i, item := range t {
			parts[i] = pythonRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *Object:
		if t == nil {
			return "None"
		}
		parts := make([]string, 0, len(t.Keys))
		for _, k := range t.Keys {
			parts = append(parts, pythonStrRepr(k)+": "+pythonRepr(t.Values[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, pythonStrRepr(k)+": "+pythonRepr(t[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return fmt.Sprintf("%v", v)
	}
}

func pythonStrRepr(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r == rune(quote) {
				b.WriteByte('\\')
				b.WriteByte(quote)
			} else if r < 0x20 || r == 0x7f {
				_, _ = fmt.Fprintf(&b, "\\x%02x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// pythonFloatRepr 对齐 Python repr(float)（str(float) 同规则，nan/inf 除外）。
func pythonFloatRepr(f float64) string { return pyjson.FloatRepr(f) }

// FormatPythonFloat 是 json.dumps 的浮点文本（Python float.__repr__）。
func FormatPythonFloat(f float64) string {
	raw, err := pyjson.Dumps(f)
	if err != nil {
		return ""
	}
	return string(raw)
}

// DumpPythonJSON 对齐 json.dumps(value, ensure_ascii=...) 的默认分隔符（", " / ": "）。
// 值域保持原 API：JSON 基础类型、*Object、map/slice（含 ContentPart/ChatMessage）。
func DumpPythonJSON(value any, ensureASCII bool) ([]byte, error) {
	converted, err := toPyValue(value)
	if err != nil {
		return nil, err
	}
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = ensureASCII
	return pyjson.Marshal(converted, opts)
}

func toPyValue(value any) (any, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case bool:
		return v, nil
	case string:
		return v, nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return v, nil
	case float32, float64, json.Number:
		return v, nil
	case *Object:
		if v == nil {
			return nil, nil
		}
		out := make(pyjson.Object, 0, len(v.Keys))
		for _, k := range v.Keys {
			val, err := toPyValue(v.Values[k])
			if err != nil {
				return nil, err
			}
			out = append(out, pyjson.Member{Key: k, Value: val})
		}
		return out, nil
	case Object:
		return toPyValue(&v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			val, err := toPyValue(item)
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			val, err := toPyValue(item)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	case []string:
		out := make([]any, 0, len(v))
		for _, item := range v {
			out = append(out, item)
		}
		return out, nil
	case []ContentPart:
		out := make([]any, 0, len(v))
		for _, item := range v {
			val, err := toPyValue(item.toObject())
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	case []ChatMessage:
		out := make([]any, 0, len(v))
		for _, item := range v {
			val, err := toPyValue(item.toObject())
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	default:
		rv := reflect.ValueOf(value)
		kind := rv.Kind()
		if kind == reflect.Slice || kind == reflect.Array {
			out := make([]any, 0, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				val, err := toPyValue(rv.Index(i).Interface())
				if err != nil {
					return nil, err
				}
				out = append(out, val)
			}
			return out, nil
		}
		return nil, fmt.Errorf("unsupported JSON value type %T", value)
	}
}

// truncRunes 对齐 Python 字符串切片 s[:n]（按码点计）。
func truncRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n])
}

// pythonStr 是 f-string 里对非字符串值的基础格式化。
func pythonStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return pythonRepr(v)
	}
}
