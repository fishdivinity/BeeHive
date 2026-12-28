package sync

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// formatTimestamp 输出带 +00:00 的 ISO 8601，匹配 Python isoformat 的 UTC 形态。
func formatTimestamp(t time.Time) string {
	u := t.UTC()
	micro := u.Nanosecond() / 1000
	if micro == 0 {
		return u.Format("2006-01-02T15:04:05+00:00")
	}
	return u.Format("2006-01-02T15:04:05.000000+00:00")
}

// parseLooseTime 接受落盘的 SQLite 形态与 RFC 3339；naive 值按 UTC 解释。
func parseLooseTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05.999999999", s, time.UTC); err == nil {
		return t.UTC(), true
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// parsePayloadTime 把 payload 里的时间值转成 time.Time。
func parsePayloadTime(v any, loc *time.Location) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x.UTC(), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC(), true
		}
		if t, err := time.ParseInLocation("2006-01-02 15:04:05.999999999", s, time.UTC); err == nil {
			return t.UTC(), true
		}
		if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC); err == nil {
			return t.UTC(), true
		}
		if loc != nil {
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc); err == nil {
				return t.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		return pyjson.NumberTruthy(x)
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// looseString 对齐上游 _as_str，但空串保留为空串而不是 NULL。
// 客户端用 accountId:"" 表达“清空账户”，折叠成 NULL 会让这个操作失效。
func looseString(v any) *string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s := strings.TrimSpace(x)
		return &s
	case []byte:
		s := strings.TrimSpace(string(x))
		return &s
	case bool:
		s := strconv.FormatBool(x)
		return &s
	case float64:
		s := pyjson.FloatRepr(x)
		return &s
	case float32:
		s := pyjson.FloatRepr(float64(x))
		return &s
	case int:
		s := strconv.Itoa(x)
		return &s
	case int64:
		s := strconv.FormatInt(x, 10)
		return &s
	case json.Number:
		s := pyjson.NumberString(x)
		return &s
	default:
		return nil
	}
}

func looseFloat(v any, def float64) float64 {
	switch x := v.(type) {
	case nil:
		return def
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		if !ok {
			return def
		}
		return f
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return def
		}
		return f
	default:
		return def
	}
}

func looseFloatOrNil(v any) *float64 {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case float64:
		return &x
	case float32:
		f := float64(x)
		return &f
	case int:
		f := float64(x)
		return &f
	case int64:
		f := float64(x)
		return &f
	case bool:
		f := 0.0
		if x {
			f = 1.0
		}
		return &f
	case json.Number:
		f, ok := pyjson.NumberFloat(x)
		if !ok {
			return nil
		}
		return &f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil
		}
		return &f
	default:
		return nil
	}
}

func looseInt(v any, def int64) int64 {
	switch x := v.(type) {
	case nil:
		return def
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, ok := pyjson.NumberFloat(x)
		if !ok {
			return def
		}
		return int64(f)
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return def
		}
		return i
	default:
		return def
	}
}

func looseIntOrNil(v any) *int64 {
	if v == nil {
		return nil
	}
	i := looseInt(v, 0)
	return &i
}

// looseBool 的真值集合与上游 _as_bool 一致。
func looseBool(v any, def bool) bool {
	switch x := v.(type) {
	case nil:
		return def
	case bool:
		return x
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		return pyjson.NumberTruthy(x)
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		switch s {
		case "true", "1", "yes", "y", "t":
			return true
		case "false", "0", "no", "n", "f", "":
			return false
		default:
			return def
		}
	default:
		return def
	}
}

// parseStoredTime 解析 store.FormatTime 落盘的时间；也宽容旧的 RFC3339。
func parseStoredTime(raw string) (time.Time, error) {
	if t, ok := parseLooseTime(raw); ok {
		return t, nil
	}
	return store.ParseTime(raw)
}
