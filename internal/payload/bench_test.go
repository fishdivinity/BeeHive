package payload

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

var benchmarkPayload = map[string]any{
	"syncId": "tx_bench", "type": "expense", "amount": 38.5,
	"happenedAt": "2026-01-02T03:04:05+00:00", "note": "benchmark note 中文",
	"tags": []any{"a", "b"}, "attachments": []any{},
}

func BenchmarkPlaintextEncode(b *testing.B) {
	codec := Identity()
	view, _ := codec.FromFields(benchmarkPayload)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := codec.Encode(view); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPlaintextDecode(b *testing.B) {
	raw, err := EncodeFields(benchmarkPayload)
	if err != nil {
		b.Fatal(err)
	}
	codec := Identity()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := codec.Decode(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPyjsonEncodeBaseline(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := pyjson.Dumps(benchmarkPayload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONDecodeBaseline(b *testing.B) {
	raw, err := pyjson.Dumps(benchmarkPayload)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		var out map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&out); err != nil {
			b.Fatal(err)
		}
	}
}
