package pyjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestAppendAndWriteMatchMarshalVectors 用 Python 语料同时核对 Marshal、Append
// 与 Write：成功用例三者字节一致，NaN/allow_nan=false 用例三者都返回 ErrNaN。
func TestAppendAndWriteMatchMarshalVectors(t *testing.T) {
	doc, _, _ := loadVectors(t)
	prefix := []byte("prefix\x00")
	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			obj, err := DecodeOrdered([]byte(c.Input))
			if err != nil {
				t.Fatalf("DecodeOrdered(%s): %v", c.Input, err)
			}
			opts := c.Options.toOptions(t)
			want, marshalErr := Marshal(obj, opts)
			var buf bytes.Buffer
			writeErr := Write(&buf, obj, opts)
			appended, appendErr := Append(prefix, obj, opts)
			encoded, stringErr := EncodeString(obj, opts)
			if c.ExpectError {
				if !errors.Is(marshalErr, ErrNaN) || !errors.Is(writeErr, ErrNaN) || !errors.Is(appendErr, ErrNaN) || !errors.Is(stringErr, ErrNaN) {
					t.Fatalf("allow_nan=false errors: Marshal=%v Write=%v Append=%v EncodeString=%v, want ErrNaN", marshalErr, writeErr, appendErr, stringErr)
				}
				return
			}
			if marshalErr != nil || writeErr != nil || appendErr != nil || stringErr != nil {
				t.Fatalf("unexpected errors: Marshal=%v Write=%v Append=%v EncodeString=%v", marshalErr, writeErr, appendErr, stringErr)
			}
			if string(want) != c.Expected {
				t.Fatalf("Marshal bytes = %q, want %q", want, c.Expected)
			}
			if !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("Write bytes = %q, want %q", buf.Bytes(), want)
			}
			wantAppend := make([]byte, 0, len(prefix)+len(want))
			wantAppend = append(wantAppend, prefix...)
			wantAppend = append(wantAppend, want...)
			if !bytes.Equal(appended, wantAppend) {
				t.Fatalf("Append(prefix) = %q, want %q", appended, wantAppend)
			}
			if encoded != string(want) {
				t.Fatalf("EncodeString = %q, want %q", encoded, want)
			}
		})
	}
}

type streamInner struct {
	Z int    `json:"z"`
	A string `json:"a,omitempty"`
}

type streamSample struct {
	ID     string    `json:"id"`
	Count  int       `json:"count,string"`
	Empty  string    `json:"empty,omitempty"`
	Zero   int       `json:"zero,omitempty"`
	When   time.Time `json:"when"`
	Hidden string    `json:"-"`
	*streamInner
	Flag  bool    `json:"flag,omitempty"`
	Ratio float64 `json:"ratio,omitzero"`
	Skip  *int    `json:"skip,omitempty"`
}

type (
	streamNamedString string
	streamNamedInt    int
)

func streamSpecialCases() []struct {
	name    string
	value   any
	opts    Options
	wantErr error
} {
	nanOpts := DefaultOptions()
	noNaN := DefaultOptions()
	noNaN.AllowNaN = false
	sortedUTF8 := DefaultOptions()
	sortedUTF8.SortKeys = true
	sortedUTF8.EnsureASCII = false
	indent := DefaultOptions()
	indent.Indent = 2
	indentCompact := indent
	indentCompact.Separators = [2]string{",", ":"}
	indentSpaced := indent
	indentSpaced.Separators = [2]string{", ", ": "}
	compactUTF8 := DefaultOptions()
	compactUTF8.EnsureASCII = false
	compactUTF8.Separators = [2]string{",", ":"}
	partialItem := DefaultOptions()
	partialItem.Separators = [2]string{",", ""}
	partialKey := DefaultOptions()
	partialKey.Separators = [2]string{"", ":"}
	timeValue := time.Date(2026, 3, 4, 5, 6, 7, 123456000, time.UTC)
	bigValue, ok := new(big.Int).SetString("123456789012345678901234567890", 10)
	if !ok {
		panic("invalid big.Int fixture")
	}
	inner := &streamInner{Z: 2, A: "x"}
	entry := 7
	return []struct {
		name    string
		value   any
		opts    Options
		wantErr error
	}{
		{"object_duplicate_nan", Object{{Key: "b", Value: 1}, {Key: "a", Value: "<&>中文\u2028"}, {Key: "b", Value: math.NaN()}}, nanOpts, nil},
		{"object_duplicate_nan_sorted_utf8", Object{{Key: "b", Value: 1}, {Key: "a", Value: "<&>中文\u2028"}, {Key: "b", Value: math.NaN()}}, sortedUTF8, nil},
		{"object_nan_rejected", Object{{Key: "a", Value: math.Inf(1)}}, noNaN, ErrNaN},
		{"map_sorted", map[string]any{"z": 1, "a": []any{2.5, true, nil}, "中文": "值<&>"}, sortedUTF8, nil},
		{"empty_containers", Object{}, DefaultOptions(), nil},
		{"nil_containers", []any{[]any(nil), map[string]int(nil), (*int)(nil), nil}, DefaultOptions(), nil},
		{"raw_and_number", []any{Raw(`{"b": 1, "a": 2}`), json.RawMessage(`[1.5, NaN]`), json.Number("1e3"), Raw(nil), bigValue}, nanOpts, nil},
		{"raw_invalid", Raw(`{"a":1,}`), DefaultOptions(), ErrInvalidJSON},
		{"time_and_named", []any{timeValue, streamNamedString("中文"), streamNamedInt(42)}, DefaultOptions(), nil},
		{"struct_tags", streamSample{ID: "id", Count: 7, When: timeValue, streamInner: inner, Ratio: 1.5}, DefaultOptions(), nil},
		{"struct_tags_indented_sorted", streamSample{ID: "id", Count: 7, Empty: "x", When: timeValue, Flag: true}, sortedUTF8, nil},
		{"struct_quoted_pointer", struct {
			N *int `json:"n,string"`
		}{N: &entry}, DefaultOptions(), nil},
		{"indent2", Object{{Key: "a", Value: []any{1, 2.0}}, {Key: "b", Value: Object{}}, {Key: "c", Value: []any{}}}, indent, nil},
		{"indent2_compact_separators", Object{{Key: "a", Value: []any{1, 2}}, {Key: "b", Value: Object{{Key: "x", Value: 1}}}}, indentCompact, nil},
		{"indent2_spaced_separators", Object{{Key: "a", Value: []any{1, 2}}, {Key: "b", Value: Object{{Key: "x", Value: 1}}}}, indentSpaced, nil},
		{"compact_separators", Object{{Key: "a", Value: []any{1, 2}}, {Key: "b", Value: Object{{Key: "x", Value: 1}}}}, compactUTF8, nil},
		{"partial_item_separator", Object{{Key: "a", Value: []any{1, 2}}, {Key: "b", Value: Object{{Key: "x", Value: 1}}}}, partialItem, nil},
		{"partial_key_separator", Object{{Key: "a", Value: []any{1, 2}}, {Key: "b", Value: Object{{Key: "x", Value: 1}}}}, partialKey, nil},
		{"unsupported_map_key", map[int]string{1: "x"}, DefaultOptions(), ErrUnsupportedMapKey},
		{"unsupported_func", func() {}, DefaultOptions(), ErrUnsupportedType},
	}
}

func TestAppendAndWriteSpecialCasesMatchMarshal(t *testing.T) {
	prefix := []byte("prefix:")
	for _, tc := range streamSpecialCases() {
		t.Run(tc.name, func(t *testing.T) {
			want, marshalErr := Marshal(tc.value, tc.opts)
			var buf bytes.Buffer
			writeErr := Write(&buf, tc.value, tc.opts)
			appended, appendErr := Append(prefix, tc.value, tc.opts)
			encoded, stringErr := EncodeString(tc.value, tc.opts)
			if tc.wantErr != nil {
				if !errors.Is(marshalErr, tc.wantErr) || !errors.Is(writeErr, tc.wantErr) || !errors.Is(appendErr, tc.wantErr) || !errors.Is(stringErr, tc.wantErr) {
					t.Fatalf("errors: Marshal=%v Write=%v Append=%v EncodeString=%v, want errors.Is(%v)", marshalErr, writeErr, appendErr, stringErr, tc.wantErr)
				}
				return
			}
			if marshalErr != nil || writeErr != nil || appendErr != nil || stringErr != nil {
				t.Fatalf("unexpected errors: Marshal=%v Write=%v Append=%v EncodeString=%v", marshalErr, writeErr, appendErr, stringErr)
			}
			if !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("Write bytes = %q, want %q", buf.Bytes(), want)
			}
			wantAppend := make([]byte, 0, len(prefix)+len(want))
			wantAppend = append(wantAppend, prefix...)
			wantAppend = append(wantAppend, want...)
			if !bytes.Equal(appended, wantAppend) {
				t.Fatalf("Append(prefix) = %q, want %q", appended, wantAppend)
			}
			if encoded != string(want) {
				t.Fatalf("EncodeString = %q, want %q", encoded, want)
			}
			fromNil, err := Append(nil, tc.value, tc.opts)
			if err != nil || !bytes.Equal(fromNil, want) {
				t.Fatalf("Append(nil) = %q, %v; want %q", fromNil, err, want)
			}
		})
	}
}

func TestAppendAndWriteCircularReference(t *testing.T) {
	cyclic := []any{nil}
	cyclic[0] = cyclic
	opts := DefaultOptions()
	if _, err := Marshal(cyclic, opts); !errors.Is(err, ErrCircularReference) {
		t.Fatalf("Marshal circular error = %v, want ErrCircularReference", err)
	}
	if _, err := Append(nil, cyclic, opts); !errors.Is(err, ErrCircularReference) {
		t.Fatalf("Append circular error = %v, want ErrCircularReference", err)
	}
	if err := Write(io.Discard, cyclic, opts); !errors.Is(err, ErrCircularReference) {
		t.Fatalf("Write circular error = %v, want ErrCircularReference", err)
	}
}

type limitErrWriter struct {
	remaining int
	err       error
}

func (w *limitErrWriter) Write(p []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, w.err
	}
	if len(p) <= w.remaining {
		w.remaining -= len(p)
		return len(p), nil
	}
	n := w.remaining
	w.remaining = 0
	return n, w.err
}

type shortNilErrWriter struct{}

func (shortNilErrWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestWritePropagatesWriterErrors(t *testing.T) {
	sentinel := errors.New("write boom")
	if err := Write(errWriter{err: sentinel}, Object{{Key: "a", Value: 1}}, DefaultOptions()); !errors.Is(err, sentinel) {
		t.Fatalf("immediate writer error = %v, want sentinel", err)
	}
	large := Object{{Key: "content", Value: strings.Repeat("x", 256<<10)}}
	if err := Write(&limitErrWriter{remaining: 128, err: sentinel}, large, DefaultOptions()); !errors.Is(err, sentinel) {
		t.Fatalf("mid-stream writer error = %v, want sentinel", err)
	}
	if err := Write(shortNilErrWriter{}, large, DefaultOptions()); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short writer error = %v, want io.ErrShortWrite", err)
	}
}

func largeStreamObject() Object {
	content := strings.Repeat("中文<&>abc", 1<<18)
	return Object{
		{Key: "content", Value: content},
		{Key: "metadata", Value: Object{{Key: "m", Value: 2}, {Key: "zh", Value: "中文"}}},
	}
}

// TestWriteAllocationBoundedForLargeString 证明 Write 只维持固定缓冲；相同对象
// 的 Marshal 必须分配整份输出，而 Write 不应按输出大小线性分配。
func TestWriteAllocationBoundedForLargeString(t *testing.T) {
	obj := largeStreamObject()
	opts := DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true

	var beforeMarshal, afterMarshal runtime.MemStats
	runtime.ReadMemStats(&beforeMarshal)
	encoded, err := Marshal(obj, opts)
	runtime.ReadMemStats(&afterMarshal)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(encoded) < 1<<20 {
		t.Fatalf("fixture encoded to only %d bytes", len(encoded))
	}
	marshalAlloc := afterMarshal.TotalAlloc - beforeMarshal.TotalAlloc

	var beforeWrite, afterWrite runtime.MemStats
	runtime.ReadMemStats(&beforeWrite)
	if err := Write(io.Discard, obj, opts); err != nil {
		t.Fatalf("Write: %v", err)
	}
	runtime.ReadMemStats(&afterWrite)
	writeAlloc := afterWrite.TotalAlloc - beforeWrite.TotalAlloc
	if writeAlloc > 1<<20 {
		t.Fatalf("Write allocated %d bytes for %d-byte output, want <= 1 MiB", writeAlloc, len(encoded))
	}
	if writeAlloc >= marshalAlloc {
		t.Fatalf("Write allocated %d bytes, Marshal allocated %d bytes; streaming should use materially less", writeAlloc, marshalAlloc)
	}
	t.Logf("encoded=%d bytes: Marshal TotalAlloc delta=%d bytes, Write TotalAlloc delta=%d bytes",
		len(encoded), marshalAlloc, writeAlloc)
}

func snapshotBenchmarkObject() Object {
	content := largeSnapshotContent(8 << 20)
	return Object{
		{Key: "content", Value: content},
		{Key: "extra", Value: Object{{Key: "z", Value: 1}, {Key: "a", Value: []any{2.5, 3}}}},
		{Key: "metadata", Value: Object{{Key: "m", Value: 2}, {Key: "zh", Value: "中文"}}},
	}
}

func snapshotBenchmarkOptions(sortKeys bool) Options {
	opts := DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = sortKeys
	return opts
}

func BenchmarkMarshalSnapshotObject(b *testing.B) {
	obj := snapshotBenchmarkObject()
	opts := snapshotBenchmarkOptions(false)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Marshal(obj, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAppendSnapshotObject(b *testing.B) {
	obj := snapshotBenchmarkObject()
	opts := snapshotBenchmarkOptions(false)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Append(nil, obj, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteSnapshotObject(b *testing.B) {
	obj := snapshotBenchmarkObject()
	opts := snapshotBenchmarkOptions(true)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Write(io.Discard, obj, opts); err != nil {
			b.Fatal(err)
		}
	}
}
