package importdata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// JSONObject 是保序 JSON 对象（对齐 Python dict 插入顺序，用于 SSE 帧）。
type JSONObject struct {
	Keys   []string
	Values map[string]any
}

// NewJSONObject 构造空有序对象。
func NewJSONObject() *JSONObject {
	return &JSONObject{Values: map[string]any{}}
}

// Set 写入键值（已存在键保持原位置）。
func (o *JSONObject) Set(key string, value any) *JSONObject {
	if o.Values == nil {
		o.Values = map[string]any{}
	}
	if _, exists := o.Values[key]; !exists {
		o.Keys = append(o.Keys, key)
	}
	o.Values[key] = value
	return o
}

// DumpPythonJSON 对齐 json.dumps(value, ensure_ascii=...) 默认分隔符（", " / ": "）。
// 值域保持原 API：JSON 基础类型、*JSONObject 与嵌套 map/slice；其它 Go 类型返回错误。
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
	case *JSONObject:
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
	case JSONObject:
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
	default:
		return nil, fmt.Errorf("unsupported JSON value type %T", value)
	}
}

// TruncRunes 按码点截断（对齐 Python 字符串切片 [:n]）。
func TruncRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	rs := []rune(s)
	return string(rs[:n])
}

// SSEEvent 对齐 upstream _sse_event：`event: <name>\ndata: <json>\n\n`（ensure_ascii=False）。
func SSEEvent(event string, data any) ([]byte, error) {
	raw, err := DumpPythonJSON(data, false)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("event: ")
	b.WriteString(event)
	b.WriteString("\ndata: ")
	b.Write(raw)
	b.WriteString("\n\n")
	return b.Bytes(), nil
}

// StageEntityEvent 生成 accounts / categories / tags 的 stage 帧。
func StageEntityEvent(stage string, done, total int) ([]byte, error) {
	data := NewJSONObject().Set("stage", stage).Set("done", done).Set("total", total)
	return SSEEvent("stage", data)
}

// StageTransactionsEvent 生成 transactions 的 stage 帧（含 skipped）。
func StageTransactionsEvent(done, total, skipped int) ([]byte, error) {
	data := NewJSONObject().
		Set("stage", "transactions").
		Set("done", done).
		Set("total", total).
		Set("skipped", skipped)
	return SSEEvent("stage", data)
}

// CompleteEvent 生成 execute 成功 complete 帧。
func CompleteEvent(createdTxCount, skippedCount int, newChangeID int64) ([]byte, error) {
	data := NewJSONObject().
		Set("created_tx_count", createdTxCount).
		Set("skipped_count", skippedCount).
		Set("new_change_id", newChangeID)
	return SSEEvent("complete", data)
}

// ErrorPayload 是 SSE error 帧的数据体（预检带 total_errors，运行期不带）。
type ErrorPayload struct {
	Code      string
	RowNumber int
	FieldName *string
	Message   string
	RawLine   string
}

func errorEventData(p ErrorPayload, totalErrors *int) *JSONObject {
	var fieldName any
	if p.FieldName != nil {
		fieldName = *p.FieldName
	}
	data := NewJSONObject().
		Set("code", p.Code).
		Set("row_number", p.RowNumber).
		Set("field_name", fieldName).
		Set("message", p.Message).
		Set("raw_line", TruncRunes(p.RawLine, 300))
	if totalErrors != nil {
		data.Set("total_errors", *totalErrors)
	}
	return data
}

// PreflightErrorEvent 生成 apply_mapping 预检失败的单条 error 帧（含 total_errors）。
func PreflightErrorEvent(err ImportError, totalErrors int) ([]byte, error) {
	data := errorEventData(ErrorPayload{
		Code:      err.Code,
		RowNumber: err.RowNumber,
		FieldName: err.FieldName,
		Message:   err.Message,
		RawLine:   err.RawLine,
	}, &totalErrors)
	return SSEEvent("error", data)
}

// RuntimeErrorEvent 生成 execute 运行期失败的单条 error 帧（无 total_errors）。
func RuntimeErrorEvent(code string, rowNumber int, fieldName *string, message, rawLine string) ([]byte, error) {
	data := errorEventData(ErrorPayload{
		Code:      code,
		RowNumber: rowNumber,
		FieldName: fieldName,
		Message:   message,
		RawLine:   rawLine,
	}, nil)
	return SSEEvent("error", data)
}
