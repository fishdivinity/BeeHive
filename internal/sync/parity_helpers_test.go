package sync

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

func TestNumberHelpersPythonSemantics(t *testing.T) {
	// Python _as_str / str(): 5→"5"，5.0→"5.0"，1e3→"1000.0"；float rep 走 repr。
	for _, c := range []struct {
		in   any
		want string
	}{
		{json.Number("5"), "5"},
		{json.Number("5.0"), "5.0"},
		{json.Number("1e3"), "1000.0"},
		{json.Number("-0"), "0"},
		{json.Number("9007199254740993"), "9007199254740993"},
		{float64(5), "5.0"},
		{float64(1e20), "1e+20"},
		{int64(5), "5"},
		{float32(5.5), "5.5"},
	} {
		got := looseString(c.in)
		if got == nil || *got != c.want {
			t.Errorf("looseString(%#v) = %v want %q", c.in, got, c.want)
		}
	}
	if looseString(nil) != nil {
		t.Error("looseString(nil) should be nil")
	}
	for _, c := range []struct {
		in   json.Number
		want bool
	}{
		{"0", false},
		{"0.0", false},
		{"-0.0", false},
		{"-0", false},
		{"1", true},
		{"0.5", true},
		{"1e-400", false},
		{"1e400", true},
		{"9007199254740993", true},
	} {
		if got := isTruthy(c.in); got != c.want {
			t.Errorf("isTruthy(%q) = %v want %v", c.in, got, c.want)
		}
		if got := looseBool(c.in, true); got != c.want {
			t.Errorf("looseBool(%q) = %v want %v", c.in, got, c.want)
		}
	}
	if isTruthy("0") != true || isTruthy("") != false || isTruthy(float64(0)) != false {
		t.Error("isTruthy Python truthiness mismatch")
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
		{float64(2.5), 2.5, true},
		{int64(3), 3, true},
		{true, 1, true},
		{"4.5", 4.5, true},
	} {
		if got := looseFloat(c.in, 7); got != c.want {
			t.Errorf("looseFloat(%#v) = %v want %v", c.in, got, c.want)
		}
		gotNil := looseFloatOrNil(c.in)
		if c.ok != (gotNil != nil) || (gotNil != nil && *gotNil != c.want) {
			t.Errorf("looseFloatOrNil(%#v) = %v ok want %v ok=%v", c.in, gotNil, c.want, c.ok)
		}
	}
	if f, ok := pyjson.NumberFloat(json.Number("1e400")); ok && !math.IsInf(f, 1) {
		t.Error("NumberFloat inf")
	}
	for _, c := range []struct {
		in   any
		want int64
	}{
		{json.Number("5"), 5},
		{json.Number("5.9"), 5},
		{json.Number("-5.9"), -5},
		{json.Number("9007199254740993"), 9007199254740993},
		{true, 1},
		{false, 0},
		{float64(3.9), 3},
		{int64(4), 4},
		{"6", 6},
	} {
		if got := looseInt(c.in, 9); got != c.want {
			t.Errorf("looseInt(%#v) = %d want %d", c.in, got, c.want)
		}
	}
	if n := looseIntOrNil(json.Number("5")); n == nil || *n != 5 {
		t.Errorf("looseIntOrNil(5) = %v", n)
	}
	if f, ok := toFloat(json.Number("5.0")); !ok || f != 5 {
		t.Errorf("toFloat(5.0) = %v,%v", f, ok)
	}
}
