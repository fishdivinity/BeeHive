package pyjson

import (
	"errors"
	"math"
	"math/big"
	"reflect"
	"strings"
	"testing"
)

func TestDecodeOrderedTypesAndNumberSemantics(t *testing.T) {
	v, err := DecodeOrdered([]byte(`{"z": 1, "a": 2, "z": 3}`))
	if err != nil {
		t.Fatal(err)
	}
	obj, ok := v.(Object)
	if !ok {
		t.Fatalf("object decoded as %T, want Object", v)
	}
	if len(obj) != 2 || obj[0].Key != "z" || obj[0].Value != int64(3) || obj[1].Key != "a" || obj[1].Value != int64(2) {
		t.Fatalf("duplicate/order semantics = %#v", obj)
	}
	// 重复键保持首次位置、末次值，与 Python json.loads('{"z":1,"a":2,"z":3}') 的 {'z':3,'a':2} 一致。
	if got, err := Dumps(obj); err != nil || string(got) != `{"z": 3, "a": 2}` {
		t.Fatalf("re-dumps duplicate object = %q, %v", got, err)
	}

	cases := []struct {
		input string
		want  any
	}{
		{`null`, nil},
		{`true`, true},
		{`false`, false},
		{`"hi"`, "hi"},
		{`""`, ""},
		{`0`, int64(0)},
		{`-0`, int64(0)},
		{`-17`, int64(-17)},
		{`9223372036854775807`, int64(math.MaxInt64)},
		{`-9223372036854775808`, int64(math.MinInt64)},
		{`1.0`, float64(1)},
		{`1e3`, float64(1000)},
		{`1E+3`, float64(1000)},
		{`1.50`, float64(1.5)},
		{`1e-4`, float64(1e-4)},
		{`NaN`, math.NaN()},
		{`Infinity`, math.Inf(1)},
		{`-Infinity`, math.Inf(-1)},
		{`1e400`, math.Inf(1)},
		{`-1e400`, math.Inf(-1)},
		{`1e-400`, float64(0)},
	}
	for _, c := range cases {
		got, err := DecodeOrdered([]byte(c.input))
		if err != nil {
			t.Errorf("DecodeOrdered(%s): %v", c.input, err)
			continue
		}
		if f, ok := c.want.(float64); ok && math.IsNaN(f) {
			gf, ok := got.(float64)
			if !ok || !math.IsNaN(gf) {
				t.Errorf("DecodeOrdered(%s) = %#v, want NaN", c.input, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("DecodeOrdered(%s) = %#v (%T), want %#v (%T)", c.input, got, got, c.want, c.want)
		}
	}

	// -0.0 与下溢必须保留符号位：-0.0 与 1e-400 不同。
	negZero, err := DecodeOrdered([]byte(`-0.0`))
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := negZero.(float64); !ok || f != 0 || !math.Signbit(f) {
		t.Fatalf("-0.0 decoded as %#v, want negative zero float64", negZero)
	}
	under, err := DecodeOrdered([]byte(`-1e-400`))
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := under.(float64); !ok || f != 0 || !math.Signbit(f) {
		t.Fatalf("-1e-400 decoded as %#v, want negative zero float64", under)
	}

	// 超出 int64 的整数是 *big.Int，不丢精度。
	bigV, err := DecodeOrdered([]byte(`18446744073709551616`))
	if err != nil {
		t.Fatal(err)
	}
	z, ok := bigV.(*big.Int)
	if !ok {
		t.Fatalf("big int decoded as %T, want *big.Int", bigV)
	}
	if z.String() != "18446744073709551616" {
		t.Fatalf("big int = %s", z.String())
	}
	negBig, err := DecodeOrdered([]byte(`-123456789012345678901234567890`))
	if err != nil {
		t.Fatal(err)
	}
	if zb, ok := negBig.(*big.Int); !ok || zb.String() != "-123456789012345678901234567890" {
		t.Fatalf("negative big int = %#v", negBig)
	}

	// 空容器非 nil，保证重新编码为 [] / {} 而不是 null。
	arrV, err := DecodeOrdered([]byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if arr, ok := arrV.([]any); !ok || arr == nil {
		t.Fatalf("empty array = %#v (%T), want non-nil []any", arrV, arrV)
	}
	objV, err := DecodeOrdered([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := objV.(Object); !ok || o == nil {
		t.Fatalf("empty object = %#v (%T), want non-nil Object", objV, objV)
	}
	if got, err := Dumps([]any{arrV, objV}); err != nil || string(got) != "[[], {}]" {
		t.Fatalf("empty containers re-dumps = %q, %v", got, err)
	}
}

func TestDecodeOrderedStringsAndEscapes(t *testing.T) {
	got, err := DecodeOrdered([]byte(`"\u4e2d\u6587\ud83d\ude00\/\"\\\b\f\n\r\t\u0000\u001f\u007f"`))
	if err != nil {
		t.Fatal(err)
	}
	want := "中文😀/\"\\\b\f\n\r\t\x00\x1f\x7f"
	if got != want {
		t.Fatalf("decoded string = %q, want %q", got, want)
	}
	// 大小写十六进制都接受，且代理对必须成对组合。
	got, err = DecodeOrdered([]byte(`"\uD83D\uDE00\u00E9\u00e9"`))
	if err != nil {
		t.Fatal(err)
	}
	if got != "😀éé" {
		t.Fatalf("decoded surrogate/hex = %q", got)
	}
	// 原始 UTF-8 多字节、U+2028/2029、DEL 原样保留。
	raw := "\"中文\u2028\u2029\x7f<>&\""
	got, err = DecodeOrdered([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got != "中文\u2028\u2029\x7f<>&" {
		t.Fatalf("decoded raw UTF-8 = %q", got)
	}
	// 转义后紧跟普通文本再跟转义，验证缓冲区拼接。
	got, err = DecodeOrdered([]byte(`"a\nb\td\u0000e"`))
	if err != nil {
		t.Fatal(err)
	}
	if got != "a\nb\td\x00e" {
		t.Fatalf("decoded mixed escapes = %q", got)
	}
}

func TestDecodeOrderedWhitespace(t *testing.T) {
	v, err := DecodeOrdered([]byte(" \t\r\n{ \"a\" : [ 1 , 2 ] }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Dumps(v); err != nil || string(got) != `{"a": [1, 2]}` {
		t.Fatalf("whitespace decode = %q, %v", got, err)
	}
}

func TestDecodeOrderedRejects(t *testing.T) {
	cases := []struct {
		name    string
		input   []byte
		wantErr error
	}{
		{"empty", []byte(""), ErrInvalidJSON},
		{"whitespace_only", []byte("  \n"), ErrInvalidJSON},
		{"extra_data", []byte("1 2"), ErrInvalidJSON},
		{"trailing_garbage", []byte(`{"a":1}x`), ErrInvalidJSON},
		{"bom", []byte("\xef\xbb\xbf{}"), ErrInvalidJSON},
		{"single_quotes", []byte("'a'"), ErrInvalidJSON},
		{"unquoted_key", []byte("{a:1}"), ErrInvalidJSON},
		{"trailing_comma_array", []byte("[1,]"), ErrInvalidJSON},
		{"trailing_comma_object", []byte(`{"a":1,}`), ErrInvalidJSON},
		{"missing_colon", []byte(`{"a" 1}`), ErrInvalidJSON},
		{"missing_comma", []byte(`[1 2]`), ErrInvalidJSON},
		{"unterminated_string", []byte(`"abc`), ErrInvalidJSON},
		{"unterminated_object", []byte(`{"a":1`), ErrInvalidJSON},
		{"unterminated_array", []byte(`[1`), ErrInvalidJSON},
		{"raw_control_char", []byte("\"a\nb\""), ErrInvalidJSON},
		{"raw_nul", []byte("\"a\x00b\""), ErrInvalidJSON},
		{"invalid_escape", []byte(`"\x41"`), ErrInvalidJSON},
		{"invalid_unicode_escape", []byte(`"\u12g4"`), ErrInvalidJSON},
		{"incomplete_unicode_escape", []byte(`"\u12"`), ErrInvalidJSON},
		{"lone_high_surrogate", []byte(`"\ud800"`), ErrInvalidJSON},
		{"lone_high_surrogate_followed_by_text", []byte(`"\ud800\u0041"`), ErrInvalidJSON},
		{"lone_low_surrogate", []byte(`"\udc00"`), ErrInvalidJSON},
		{"leading_zero", []byte("01"), ErrInvalidJSON},
		{"leading_plus", []byte("+1"), ErrInvalidJSON},
		{"trailing_dot", []byte("1."), ErrInvalidJSON},
		{"leading_dot", []byte(".5"), ErrInvalidJSON},
		{"exp_no_digits", []byte("1e"), ErrInvalidJSON},
		{"minus_only", []byte("-"), ErrInvalidJSON},
		{"bad_literal_True", []byte("True"), ErrInvalidJSON},
		{"bad_literal_nan_lower", []byte("nan"), ErrInvalidJSON},
		{"bad_literal_inf_lower", []byte("inf"), ErrInvalidJSON},
		{"neg_nan", []byte("-NaN"), ErrInvalidJSON},
		{"bad_keyword", []byte("tru"), ErrInvalidJSON},
		{"comment", []byte("/*x*/1"), ErrInvalidJSON},
		{"invalid_utf8_raw", []byte("{\"a\":\"\xff\"}"), ErrInvalidUTF8},
		{"invalid_utf8_truncated", []byte("\"\xe4\xb8\""), ErrInvalidUTF8},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := DecodeOrdered(c.input)
			if err == nil {
				t.Fatalf("DecodeOrdered(%q) = %#v, want error", c.input, v)
			}
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("DecodeOrdered(%q) error = %v, want errors.Is(%v)", c.input, err, c.wantErr)
			}
		})
	}
}

func TestDecodeOrderedDepthLimit(t *testing.T) {
	okInput := strings.Repeat("[", maxDepth) + strings.Repeat("]", maxDepth)
	if _, err := DecodeOrdered([]byte(okInput)); err != nil {
		t.Fatalf("depth %d should decode: %v", maxDepth, err)
	}
	tooDeep := strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1)
	_, err := DecodeOrdered([]byte(tooDeep))
	if !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, ErrMaxDepth) {
		t.Fatalf("depth %d error = %v, want ErrInvalidJSON+ErrMaxDepth", maxDepth+1, err)
	}
}

func TestDecodeOrderedRoundTripThroughMarshal(t *testing.T) {
	input := `{"b": [1, 1.0, 1e2, -0.0, 123456789012345678901234567890], "a": {"中文": "值<&>\u2028😀"}, "ctl": "\u0000\t\n"}`
	v, err := DecodeOrdered([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{EnsureASCII: false, AllowNaN: true}
	got, err := Marshal(v, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"b\": [1, 1.0, 100.0, -0.0, 123456789012345678901234567890], \"a\": {\"中文\": \"值<&>\u2028😀\"}, \"ctl\": \"\\u0000\\t\\n\"}"
	if string(got) != want {
		t.Fatalf("round-trip = %q\n        want %q", got, want)
	}
}
