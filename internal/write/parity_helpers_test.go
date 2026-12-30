package write

import (
	"encoding/json"
	"testing"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

func TestWriteNumberHelpersPythonSemantics(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{
		{json.Number("5"), "5"},
		{json.Number("5.0"), "5.0"},
		{json.Number("1e3"), "1000.0"},
		{json.Number("-0"), "0"},
		{float64(5), "5.0"},
		{float32(5.5), "5.5"},
		{int64(5), "5"},
	} {
		if got := looseString(c.in); got == nil || *got != c.want {
			t.Errorf("looseString(%#v) = %v want %q", c.in, got, c.want)
		}
	}
	if looseString(nil) != nil {
		t.Error("looseString(nil) should be nil")
	}
	if got := stringValue(json.Number("5.0")); got != "5.0" {
		t.Errorf("stringValue(5.0) = %q", got)
	}
	if got := stringValue(json.Number("5")); got != "5" {
		t.Errorf("stringValue(5) = %q", got)
	}
	for _, c := range []struct {
		in   json.Number
		want bool
	}{
		{"0", false}, {"0.0", false}, {"-0.0", false}, {"1", true}, {"0.5", true}, {"1e-400", false},
	} {
		if got := looseBool(c.in, true); got != c.want {
			t.Errorf("looseBool(%q) = %v want %v", c.in, got, c.want)
		}
	}
	for _, c := range []struct {
		in   any
		want float64
		ok   bool
	}{
		{json.Number("5"), 5, true},
		{json.Number("5.5"), 5.5, true},
		{json.Number("1e3"), 1000, true},
		{json.Number("bad"), 7, false},
		{true, 1, true},
		{float64(2.5), 2.5, true},
	} {
		if got := looseFloat(c.in, 7); got != c.want {
			t.Errorf("looseFloat(%#v) = %v want %v", c.in, got, c.want)
		}
		n := looseFloatOrNil(c.in)
		if c.ok != (n != nil) || (n != nil && *n != c.want) {
			t.Errorf("looseFloatOrNil(%#v) = %v want %v ok=%v", c.in, n, c.want, c.ok)
		}
	}
	for _, c := range []struct {
		in   any
		want int64
	}{
		{json.Number("5"), 5},
		{json.Number("5.9"), 5},
		{json.Number("-5.9"), -5},
		{json.Number("9007199254740993"), 9007199254740993},
	} {
		if got := looseInt(c.in, 9); got != c.want {
			t.Errorf("looseInt(%#v) = %d want %d", c.in, got, c.want)
		}
	}
	if n := looseIntOrNil(json.Number("5")); n == nil || *n != 5 {
		t.Errorf("looseIntOrNil(5) = %v", n)
	}
	// 投影 JSON 列回读保留数字来源类型（123 为 int64，1.5 为 float64）。
	arr, ok := jsonAnyValue(`[{"cloudFileId":"f1","sizeBytes":123,"ratio":1.5}]`).([]any)
	if !ok || len(arr) != 1 {
		t.Fatalf("jsonAnyValue = %#v", jsonAnyValue(`[{"cloudFileId":"f1","sizeBytes":123,"ratio":1.5}]`))
	}
	entry, ok := arr[0].(pyjson.Object)
	if !ok {
		t.Fatalf("jsonAnyValue entry = %T want pyjson.Object", arr[0])
	}
	size, _ := entry.Get("sizeBytes")
	if v, ok := size.(int64); !ok || v != 123 {
		t.Errorf("jsonAnyValue sizeBytes = %#v (%T) want int64 123", size, size)
	}
	ratio, _ := entry.Get("ratio")
	if v, ok := ratio.(float64); !ok || v != 1.5 {
		t.Errorf("jsonAnyValue ratio = %#v (%T) want float64 1.5", ratio, ratio)
	}
}
