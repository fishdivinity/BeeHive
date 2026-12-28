package pyjson

import (
	"math"
	"math/big"
	"strconv"
	"testing"
)

// 期望值均由本机 Python 3.13.17 的 repr(float)/json.dumps(float) 输出核对。
func TestFormatPythonFloat(t *testing.T) {
	// 必须用运行期 float 相加：Go 的常量表达式 0.1+0.2 会精确舍入为 0.3。
	f01, f02 := 0.1, 0.2
	cases := []struct {
		in   float64
		want string
	}{
		{0.0, "0.0"},
		{math.Copysign(0, -1), "-0.0"},
		{1.0, "1.0"},
		{-1.0, "-1.0"},
		{100.0, "100.0"},
		{1e6, "1000000.0"},
		{1e15, "1000000000000000.0"},
		{1e16, "1e+16"},
		{1e-4, "0.0001"},
		{1e-5, "1e-05"},
		{1e-7, "1e-07"},
		{1e-10, "1e-10"},
		{f01 + f02, "0.30000000000000004"},
		{123.456, "123.456"},
		{0.000123, "0.000123"},
		{1.5e-5, "1.5e-05"},
		{1234567890123456.0, "1234567890123456.0"},
		{1234567890123456.8, "1234567890123456.8"},
		{123456789012345.6, "123456789012345.6"},
		{999999999999999.9, "999999999999999.9"},
		{9.999999999999999e15, "1e+16"},
		{9.99999999999999e15, "9999999999999990.0"},
		{5e-324, "5e-324"},
		{math.SmallestNonzeroFloat64, "5e-324"},
		{math.MaxFloat64, "1.7976931348623157e+308"},
		{float64(float32(0.1)), "0.10000000149011612"},
		{math.NaN(), "NaN"},
		{math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"},
	}
	for _, c := range cases {
		if got := formatPythonFloat(c.in); got != c.want {
			t.Errorf("formatPythonFloat(%v [%x]) = %q, want %q", c.in, math.Float64bits(c.in), got, c.want)
		}
	}
}

// FloatRepr 的期望值来自本机 Python 3.13.17：repr(float) 与 str(float)。
func TestFloatRepr(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0.0, "0.0"},
		{math.Copysign(0, -1), "-0.0"},
		{1.0, "1.0"},
		{1e16, "1e+16"},
		{1e-5, "1e-05"},
		{math.MaxFloat64, "1.7976931348623157e+308"},
		{math.NaN(), "nan"},
		{math.Inf(1), "inf"},
		{math.Inf(-1), "-inf"},
	}
	for _, c := range cases {
		if got := FloatRepr(c.in); got != c.want {
			t.Errorf("FloatRepr(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatPythonFloatThresholds(t *testing.T) {
	// 十进制指数 -4 与 15 是定点/科学计数法的边界：-5 与 16 进入科学计数法。
	sciCases := []struct {
		in   string
		want string
	}{
		{"1e15", "1000000000000000.0"},
		{"1e16", "1e+16"},
		{"9.999999999999998e15", "9999999999999998.0"},
		{"1.0000000000000002e16", "1.0000000000000002e+16"},
		{"1e-4", "0.0001"},
		{"9.999999999999999e-5", "9.999999999999999e-05"},
		{"1e-5", "1e-05"},
		{"1e-100", "1e-100"},
		{"1e100", "1e+100"},
	}
	for _, c := range sciCases {
		f, err := strconv.ParseFloat(c.in, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := formatPythonFloat(f); got != c.want {
			t.Errorf("formatPythonFloat(%s) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClassifyJSONNumber(t *testing.T) {
	valid := []struct {
		tok     string
		isFloat bool
	}{
		{"0", false},
		{"-0", false},
		{"123456789012345678901234567890", false},
		{"-9876543210", false},
		{"0.0", true},
		{"-0.0", true},
		{"1.50", true},
		{"1e3", true},
		{"1E+3", true},
		{"1e-05", true},
		{"-2.5E-10", true},
		{"5e-324", true},
	}
	for _, c := range valid {
		isFloat, ok := classifyJSONNumber(c.tok)
		if !ok || isFloat != c.isFloat {
			t.Errorf("classifyJSONNumber(%q) = (%v, %v), want (%v, true)", c.tok, isFloat, ok, c.isFloat)
		}
	}
	invalid := []string{
		"", "-", "+1", "01", "00", "-01", "1.", ".5", "1e", "1e+", "1E-",
		"1_000", "0x10", "NaN", "Infinity", "-Infinity", " 1", "1 ", "1.2.3",
	}
	for _, tok := range invalid {
		if _, ok := classifyJSONNumber(tok); ok {
			t.Errorf("classifyJSONNumber(%q) = ok, want invalid", tok)
		}
	}
}

func TestNumberFromTokenTypes(t *testing.T) {
	v, err := numberFromToken("-0")
	if err != nil {
		t.Fatal(err)
	}
	if i, ok := v.(int64); !ok || i != 0 {
		t.Fatalf("numberFromToken(-0) = %#v (%T), want int64(0)", v, v)
	}
	v, err = numberFromToken("9223372036854775807")
	if err != nil {
		t.Fatal(err)
	}
	if i, ok := v.(int64); !ok || i != math.MaxInt64 {
		t.Fatalf("MaxInt64 decode = %#v (%T)", v, v)
	}
	v, err = numberFromToken("9223372036854775808")
	if err != nil {
		t.Fatal(err)
	}
	if z, ok := v.(*big.Int); !ok || z.String() != "9223372036854775808" {
		t.Fatalf("big int decode = %#v (%T)", v, v)
	}
	v, err = numberFromToken("1e3")
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := v.(float64); !ok || f != 1000 {
		t.Fatalf("1e3 decode = %#v (%T)", v, v)
	}
	v, err = numberFromToken("-1e-400")
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := v.(float64); !ok || f != 0 || !math.Signbit(f) {
		t.Fatalf("-1e-400 decode = %#v (%T)", v, v)
	}
	if _, err := numberFromToken("01"); err == nil {
		t.Fatal("numberFromToken(01) succeeded, want error")
	}
}
