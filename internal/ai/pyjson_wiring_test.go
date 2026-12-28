package ai

import "testing"

// Python 3.13.17 oracle:
// json.dumps({"type": "chunk", "text": "中文<&>\u2028😀", "f": 1.0, "n": 1e16}, ensure_ascii=...)。
func TestDumpPythonJSONOracleBytes(t *testing.T) {
	obj := NewObject().Set("type", "chunk").Set("text", "中文<&>\u2028😀").Set("f", 1.0).Set("n", 1e16)
	utf8Raw, err := DumpPythonJSON(obj, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"type\": \"chunk\", \"text\": \"中文<&>\u2028😀\", \"f\": 1.0, \"n\": 1e+16}"; string(utf8Raw) != want {
		t.Fatalf("utf8 dump = %q want %q", utf8Raw, want)
	}
	asciiRaw, err := DumpPythonJSON(obj, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type": "chunk", "text": "\u4e2d\u6587<&>\u2028\ud83d\ude00", "f": 1.0, "n": 1e+16}`; string(asciiRaw) != want {
		t.Fatalf("ascii dump = %q want %q", asciiRaw, want)
	}
}
