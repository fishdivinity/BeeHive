package write

import (
	"encoding/json"
	"math"
	"testing"
)

// 期望值由本机 Python 3.13 生成：
// json.dumps({"method":...,"path":...,"payload": p}, sort_keys=True, ensure_ascii=False, default=str)
// 以及 sha256(raw.encode("utf-8")).hexdigest()。
func TestCanonicalJSONAndFingerprintMatchPython(t *testing.T) {
	payload := map[string]any{
		"b":   1,
		"a":   []any{38.0, 1e16, 1e15, 1e-5, 0.0001, math.Copysign(0, -1), 123.456},
		"中文":  "值<&>\u2028",
		"ctl": "a\n\t\x01",
	}
	wantRaw := `{"method": "POST", "path": "/api/v1/write/ledgers/L1/transactions", "payload": {"a": [38.0, 1e+16, 1000000000000000.0, 1e-05, 0.0001, -0.0, 123.456], "b": 1, "ctl": "a\n\t\u0001", "中文": "值<&>` + "\u2028" + `"}}`
	wantHash := "3f06ea5d2a1238c95b71404d27d5ad4f712a9ffc3bf74d551de25f97ae428bfd"
	gotRaw, err := CanonicalJSON(map[string]any{
		"method":  "POST",
		"path":    "/api/v1/write/ledgers/L1/transactions",
		"payload": payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(gotRaw) != wantRaw {
		t.Fatalf("canonical mismatch:\n got: %s\nwant: %s", gotRaw, wantRaw)
	}
	gotHash, err := Fingerprint("POST", "/api/v1/write/ledgers/L1/transactions", payload)
	if err != nil {
		t.Fatal(err)
	}
	if gotHash != wantHash {
		t.Fatalf("fingerprint = %s want %s", gotHash, wantHash)
	}

	payload2 := map[string]any{"amount": 12, "tags": []any{}, "note": nil}
	wantRaw2 := `{"method": "PATCH", "path": "/x", "payload": {"amount": 12, "note": null, "tags": []}}`
	wantHash2 := "938cb3741aad0ea36422ed3d4aea5e1d95d1150f1b621be03f29eb06ff1aed70"
	gotRaw2, err := CanonicalJSON(map[string]any{"method": "PATCH", "path": "/x", "payload": payload2})
	if err != nil {
		t.Fatal(err)
	}
	if string(gotRaw2) != wantRaw2 {
		t.Fatalf("canonical2 mismatch:\n got: %s\nwant: %s", gotRaw2, wantRaw2)
	}
	gotHash2, err := Fingerprint("PATCH", "/x", payload2)
	if err != nil {
		t.Fatal(err)
	}
	if gotHash2 != wantHash2 {
		t.Fatalf("fingerprint2 = %s want %s", gotHash2, wantHash2)
	}
}

func TestCanonicalJSONIntFloatAndNumberDistinction(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{12, "12"},
		{12.0, "12.0"},
		{json.Number("12"), "12"},
		{json.Number("12.0"), "12.0"},
		{json.Number("1e3"), "1000.0"},
		{[]byte(nil), "null"},
		{[]any(nil), "null"},
		{[]string(nil), "null"},
		{map[string]any{"k": "v"}, `{"k": "v"}`},
		{[]any{}, "[]"},
		{map[string]any{}, "{}"},
	}
	for _, c := range cases {
		got, err := CanonicalJSON(c.in)
		if err != nil {
			t.Fatalf("%#v: %v", c.in, err)
		}
		if string(got) != c.want {
			t.Errorf("%#v: got %s want %s", c.in, got, c.want)
		}
	}
}
