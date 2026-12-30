package etl

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// asStringValue 把驱动值转成文本（nil 返回空串，用于派生计算前的校验）。
func asStringValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return store.FormatTime(x)
	default:
		return fmt.Sprint(x)
	}
}

// normalizeTimeValue 把上游/Go 的时间文本解析成 UTC 并统一成落盘格式。
// 上游 SQLAlchemy 写 "YYYY-MM-DD HH:MM:SS.ffffff"，Go store.FormatTime 同形；
// 额外容忍无微秒、T 分隔与 RFC3339 偏移。
func normalizeTimeValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x.UTC()
	case []byte:
		parsed, err := parseAnyTime(string(x))
		if err != nil {
			return nil, err
		}
		t = parsed
	case string:
		parsed, err := parseAnyTime(x)
		if err != nil {
			return nil, err
		}
		t = parsed
	default:
		return nil, fmt.Errorf("时间列值类型 %T 无法解析", v)
	}
	return store.FormatTime(t), nil
}

func parseAnyTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("时间列为空串")
	}
	layouts := []string{
		"2006-01-02 15:04:05.000000",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999+00:00",
	}
	for _, layout := range layouts {
		if strings.ContainsAny(layout, "Z07") && (strings.Contains(layout, "-07") || strings.Contains(layout, "Z")) {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), nil
			}
			continue
		}
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间 %q", raw)
}

func asInt64(v any, column string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case float64:
		if x != math.Trunc(x) {
			return nil, fmt.Errorf("%s 整数列出现小数值 %v", column, x)
		}
		return int64(x), nil
	case bool:
		if x {
			return int64(1), nil
		}
		return int64(0), nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s 整数列值 %q：%w", column, x, err)
		}
		return n, nil
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s 整数列值 %q：%w", column, string(x), err)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("%s 整数列值类型 %T", column, v)
	}
}

func asFloat64(v any, column string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return nil, fmt.Errorf("%s 浮点列 %q：%w", column, x, err)
		}
		return f, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil, fmt.Errorf("%s 浮点列值 %q：%w", column, x, err)
		}
		return f, nil
	case []byte:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(x)), 64)
		if err != nil {
			return nil, fmt.Errorf("%s 浮点列值 %q：%w", column, string(x), err)
		}
		return f, nil
	default:
		return nil, fmt.Errorf("%s 浮点列值类型 %T", column, v)
	}
}

// transformValue 把源列值转成写入 Go 目标表的值。
func transformValue(kind FieldKind, v any, column string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch kind {
	case KText:
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		case time.Time:
			return store.FormatTime(x), nil
		default:
			return fmt.Sprint(x), nil
		}
	case KInt:
		return asInt64(v, column)
	case KFloat:
		return asFloat64(v, column)
	case KBool:
		n, err := asInt64(v, column)
		if err != nil {
			return nil, err
		}
		if n == nil {
			return nil, nil
		}
		if n.(int64) != 0 {
			return int64(1), nil
		}
		return int64(0), nil
	case KTime:
		return normalizeTimeValue(v)
	case KJSON:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return nil, fmt.Errorf("%s JSON 列值类型 %T", column, v)
		}
		if !json.Valid([]byte(raw)) {
			return nil, fmt.Errorf("%s JSON 列不是合法 JSON：%.80q", column, raw)
		}
		return raw, nil
	case KJSONText:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return nil, fmt.Errorf("%s JSON 文本列值类型 %T", column, v)
		}
		if strings.TrimSpace(raw) != "" && !json.Valid([]byte(raw)) {
			return nil, fmt.Errorf("%s JSON 文本列不是合法 JSON：%.80q", column, raw)
		}
		return raw, nil
	case KJSONRaw:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return nil, fmt.Errorf("%s JSON 原文列值类型 %T", column, v)
		}
		if !json.Valid([]byte(raw)) {
			return nil, fmt.Errorf("%s JSON 原文列不是合法 JSON：%.80q", column, raw)
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("未知列类型 %d", kind)
	}
}

// canonicalJSON 把 JSON 文本规范化成确定性字节：
// 对象键排序、数组保序、整数与浮点区分（1 与 1.0 不同）、float 按值归一。
func canonicalJSON(raw string) (string, error) {
	// json.Valid 拒绝尾随垃圾/多值/空串；Decode 后再确认剩余只有空白，
	// 保证整串严格，而不是只解析首个 JSON 值。
	if !json.Valid([]byte(raw)) {
		return "", fmt.Errorf("非法 JSON（%.80q）", raw)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("JSON 后存在多余值")
		}
		return "", err
	}
	var b strings.Builder
	if err := writeCanonicalJSON(&b, v); err != nil {
		return "", err
	}
	return b.String(), nil
}

func writeCanonicalJSON(b *strings.Builder, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		raw, _ := json.Marshal(x)
		b.Write(raw)
	case json.Number:
		s := x.String()
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return err
			}
			b.WriteString("f:")
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		} else {
			bi, ok := new(big.Int).SetString(s, 10)
			if !ok {
				return fmt.Errorf("非法 JSON 整数 %q", s)
			}
			b.WriteString("i:")
			b.WriteString(bi.String())
		}
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonicalJSON(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			raw, _ := json.Marshal(k)
			b.Write(raw)
			b.WriteByte(':')
			if err := writeCanonicalJSON(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("未知 JSON 值类型 %T", v)
	}
	return nil
}

// canonicalValue 把两侧的值按列语义归一化，供等值判断与行哈希。
func canonicalValue(kind FieldKind, v any) (string, error) {
	if v == nil {
		return "n:", nil
	}
	switch kind {
	case KText:
		return "s:" + asStringValue(v), nil
	case KInt:
		n, err := asInt64(v, "canonical")
		if err != nil {
			return "", err
		}
		if n == nil {
			return "n:", nil
		}
		return "i:" + strconv.FormatInt(n.(int64), 10), nil
	case KBool:
		n, err := asInt64(v, "canonical")
		if err != nil {
			return "", err
		}
		if n == nil {
			return "n:", nil
		}
		if n.(int64) != 0 {
			return "b:1", nil
		}
		return "b:0", nil
	case KFloat:
		f, err := asFloat64(v, "canonical")
		if err != nil {
			return "", err
		}
		if f == nil {
			return "n:", nil
		}
		return "f:" + strconv.FormatFloat(f.(float64), 'g', -1, 64), nil
	case KTime:
		n, err := normalizeTimeValue(v)
		if err != nil {
			return "", err
		}
		if n == nil {
			return "n:", nil
		}
		return "t:" + n.(string), nil
	case KJSON:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return "", fmt.Errorf("JSON 列值类型 %T", v)
		}
		c, err := canonicalJSON(raw)
		if err != nil {
			return "", err
		}
		return "j:" + c, nil
	case KJSONText:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return "", fmt.Errorf("JSON 文本列值类型 %T", v)
		}
		if strings.TrimSpace(raw) == "" {
			return "s:" + raw, nil
		}
		c, err := canonicalJSON(raw)
		if err != nil {
			return "", err
		}
		return "j:" + c, nil
	case KJSONRaw:
		var raw string
		switch x := v.(type) {
		case string:
			raw = x
		case []byte:
			raw = string(x)
		default:
			return "", fmt.Errorf("JSON 原文列值类型 %T", v)
		}
		if !json.Valid([]byte(raw)) {
			return "", fmt.Errorf("非法 JSON 原文（%.80q）", raw)
		}
		return "s:" + raw, nil
	default:
		return "", fmt.Errorf("未知列类型 %d", kind)
	}
}

// rowDigest 计算一行（按 target 列序）的 chain 哈希输入。
func rowDigest(cols []string, values map[string]string) string {
	h := sha256.New()
	for _, c := range cols {
		h.Write([]byte(c))
		h.Write([]byte{0})
		h.Write([]byte(values[c]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// chainDigest 把上一批摘要与本批行摘要串起来，供断点进度记录。
func chainDigest(prev string, rowHashes []string) string {
	h := sha256.New()
	h.Write([]byte(prev))
	for _, rh := range rowHashes {
		h.Write([]byte{0})
		h.Write([]byte(rh))
	}
	return hex.EncodeToString(h.Sum(nil))
}
