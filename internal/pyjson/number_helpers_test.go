package pyjson

import (
	"encoding/json"
	"math"
	"testing"
)

func TestNumberHelpersMatchPython(t *testing.T) {
	cases := []struct {
		tok    string
		str    string
		truthy bool
	}{
		{"5", "5", true},
		{"5.0", "5.0", true},
		{"1e3", "1000.0", true},
		{"-0", "0", false},
		{"-0.0", "-0.0", false},
		{"0", "0", false},
		{"0.0", "0.0", false},
		{"9007199254740993", "9007199254740993", true},
		{"1e-400", "0.0", false},
		{"-1e-400", "-0.0", false},
		{"1e400", "inf", true},
		{"-1e400", "-inf", true},
		{"NaN", "nan", true},
	}
	for _, c := range cases {
		n := json.Number(c.tok)
		if got := NumberString(n); got != c.str {
			t.Errorf("NumberString(%q) = %q want %q", c.tok, got, c.str)
		}
		if got := NumberTruthy(n); got != c.truthy {
			t.Errorf("NumberTruthy(%q) = %v want %v", c.tok, got, c.truthy)
		}
	}
	if f, ok := NumberFloat(json.Number("1e400")); !ok || !math.IsInf(f, 1) {
		t.Errorf("NumberFloat(1e400) = %v,%v want +Inf,true", f, ok)
	}
	if f, ok := NumberFloat(json.Number("-1e400")); !ok || !math.IsInf(f, -1) {
		t.Errorf("NumberFloat(-1e400) = %v,%v want -Inf,true", f, ok)
	}
	if _, ok := NumberFloat(json.Number("1x")); ok {
		t.Error("NumberFloat(1x) should fail")
	}
}
