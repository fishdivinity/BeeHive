package pyjson

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// checkValidateMatchesDecode 以 DecodeOrdered 为语义基线，核对流式校验的
// 有效性、顶层对象判定与错误类别（非法 JSON、非法 UTF-8、超深嵌套）。
func checkValidateMatchesDecode(tb testing.TB, s string) {
	tb.Helper()
	decoded, decodeErr := DecodeOrdered([]byte(s))
	validateErr := ValidateObjectString(s)
	if decodeErr == nil {
		if _, isObject := decoded.(Object); isObject {
			if validateErr != nil {
				tb.Fatalf("ValidateObjectString(%q) = %v, want nil", s, validateErr)
			}
			return
		}
		if !errors.Is(validateErr, ErrNotObject) {
			tb.Fatalf("ValidateObjectString(%q) = %v, want ErrNotObject (decoded %T)", s, validateErr, decoded)
		}
		return
	}
	if validateErr == nil || errors.Is(validateErr, ErrNotObject) {
		tb.Fatalf("ValidateObjectString(%q) = %v, want invalid JSON error like DecodeOrdered: %v", s, validateErr, decodeErr)
	}
	for _, sentinel := range []error{ErrInvalidJSON, ErrInvalidUTF8, ErrMaxDepth} {
		if errors.Is(decodeErr, sentinel) != errors.Is(validateErr, sentinel) {
			tb.Fatalf("ValidateObjectString(%q) error = %v, DecodeOrdered error = %v (sentinel %v)", s, validateErr, decodeErr, sentinel)
		}
	}
}

func TestValidateObjectStringMatchesDecodeOrdered(t *testing.T) {
	cases := []string{
		// 合法对象：标量、容器、空白、重复键、Python 常量与转义。
		`{}`,
		" \t\r\n{ \"a\" : [ 1 , 2.5 , true , false , null ] }\n",
		`{"a": "text", "b": {"c": []}, "d": {}}`,
		`{"dup": 1, "keep": "x", "dup": [2]}`,
		`{"nan": NaN, "inf": Infinity, "neg": -Infinity}`,
		`{"num": -0, "exp": 1e3, "big": 123456789012345678901234567890}`,
		`{"zh": "中文<&>\u2028", "esc": "\u0000\t\n\"\\/"}`,
		`{"emoji": "\ud83d\ude00", "pair": "\uD83D\uDE00"}`,
		// 合法 JSON 但不是对象。
		`[]`,
		`[1, 2, {"a": 1}]`,
		`"text"`,
		`""`,
		`0`,
		`-1.5e2`,
		`true`,
		`false`,
		`null`,
		`NaN`,
		`Infinity`,
		`-Infinity`,
		` "\ud83d\ude00" `,
		// 非法 JSON。
		``,
		"  \n\t",
		`1 2`,
		`{"a":1}x`,
		"\xef\xbb\xbf{}",
		`'a'`,
		`{a:1}`,
		`[1,]`,
		`{"a":1,}`,
		`{"a" 1}`,
		`{"a":}`,
		`{"a":1 "b":2}`,
		`{"a":1`,
		`[1 2]`,
		`[1`,
		"\"abc",
		"\"a\nb\"",
		"\"a\x00b\"",
		`"\x41"`,
		`"\u12g4"`,
		`"\u12"`,
		`"\ud800"`,
		`"\ud800\u0041"`,
		`"\udc00"`,
		`"\ud800\ud800"`,
		`01`,
		`+1`,
		`.5`,
		`1.`,
		`1e`,
		`1e+`,
		`-`,
		`-NaN`,
		`True`,
		`nan`,
		`inf`,
		`tru`,
		`/*x*/1`,
		`{"a": undefined}`,
		"{\"a\":\"\xff\"}",
		"{\"a\":\"\xe4\xb8\"}",
		"{\"\xff\":1}",
		"\"\xff",
		"\"\xff\\x\"",
		`{"a":1` + "\x00" + `}`,
	}
	for i, s := range cases {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			t.Logf("input = %s", strconv.Quote(s))
			checkValidateMatchesDecode(t, s)
		})
	}
}

func TestValidateObjectStringDepthLimit(t *testing.T) {
	arrayAtLimit := strings.Repeat("[", maxDepth) + strings.Repeat("]", maxDepth)
	checkValidateMatchesDecode(t, arrayAtLimit)
	arrayTooDeep := strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1)
	checkValidateMatchesDecode(t, arrayTooDeep)
	if err := ValidateObjectString(arrayTooDeep); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, ErrMaxDepth) {
		t.Fatalf("deep array error = %v, want ErrInvalidJSON+ErrMaxDepth", err)
	}

	objectAtLimit := strings.Repeat(`{"a":`, maxDepth-1) + `{}` + strings.Repeat(`}`, maxDepth-1)
	if err := ValidateObjectString(objectAtLimit); err != nil {
		t.Fatalf("object at depth %d rejected: %v", maxDepth, err)
	}
	objectTooDeep := strings.Repeat(`{"a":`, maxDepth) + `{}` + strings.Repeat(`}`, maxDepth)
	if err := ValidateObjectString(objectTooDeep); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, ErrMaxDepth) {
		t.Fatalf("deep object error = %v, want ErrInvalidJSON+ErrMaxDepth", err)
	}
}

func FuzzValidateObjectStringMatchesDecodeOrdered(f *testing.F) {
	seeds := []string{
		`{}`,
		`{"a": [1, 2.5, true, null], "b": "中文<&>\n"}`,
		`{"a": NaN, "b": -Infinity}`,
		`[1, 2]`,
		`null`,
		`{"a":1} trailing`,
		`{"a":1,}`,
		`{"\ud800": 1}`,
		"{\"a\":\"\xff\"}",
		`{"a": "\\u12"}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		checkValidateMatchesDecode(t, s)
	})
}

func largeSnapshotContent(targetBytes int) string {
	var b strings.Builder
	b.Grow(targetBytes + 256)
	b.WriteString(`{"items":[`)
	count := 0
	for b.Len() < targetBytes {
		if count > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"syncId":"tx-%07d","amount":%d.25,"note":"中文<&>\n","flags":[true,false,null]}`, count, count)
		count++
	}
	b.WriteString(`],"count":`)
	b.WriteString(strconv.Itoa(count))
	b.WriteByte('}')
	return b.String()
}

// TestValidateObjectStringLargeContentAllocations 锁住大段 content 校验不构造
// 对象树、不复制原字符串：数 MiB 输入仍应保持零分配。
func TestValidateObjectStringLargeContentAllocations(t *testing.T) {
	content := largeSnapshotContent(4 << 20)
	if err := ValidateObjectString(content); err != nil {
		t.Fatalf("large valid object rejected: %v", err)
	}

	var lastErr error
	allocs := testing.AllocsPerRun(3, func() {
		lastErr = ValidateObjectString(content)
	})
	if lastErr != nil {
		t.Fatalf("large valid object rejected: %v", lastErr)
	}
	if allocs != 0 {
		t.Fatalf("ValidateObjectString(%d bytes) allocated %.1f objects per run, want 0", len(content), allocs)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	lastErr = ValidateObjectString(content)
	runtime.ReadMemStats(&after)
	if lastErr != nil {
		t.Fatalf("large valid object rejected: %v", lastErr)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 64<<10 {
		t.Fatalf("ValidateObjectString(%d bytes) allocated %d bytes, want <= 64 KiB", len(content), delta)
	}
	t.Logf("ValidateObjectString(%d bytes): allocs/run=%.1f, TotalAlloc delta=%d bytes",
		len(content), allocs, after.TotalAlloc-before.TotalAlloc)
}

func BenchmarkValidateObjectStringLarge(b *testing.B) {
	content := largeSnapshotContent(8 << 20)
	b.SetBytes(int64(len(content)))
	b.ReportAllocs()
	b.ResetTimer()
	var err error
	for b.Loop() {
		err = ValidateObjectString(content)
	}
	if err != nil {
		b.Fatal(err)
	}
}
