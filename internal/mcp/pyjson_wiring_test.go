package mcp

import "testing"

// 期望值由本机 Python 3.13.17 生成：
// fingerprint: sha256(json.dumps(v, sort_keys=True, separators=(",", ":"), ensure_ascii=False, default=str).encode())
// encodeCursor data: json.dumps(v, sort_keys=True, separators=(",", ":"))。
func TestFingerprintAndCursorJSONMatchPythonOracle(t *testing.T) {
	v := map[string]any{"b": []any{1.0, 2}, "a": "中文<&>", "f": 1e16}
	if got := fingerprint(v); got != "2877f46ca18c967b77825dee3696ab445c13b28c3677c6c70a357c0dfcb3c3a6" {
		t.Fatalf("fingerprint = %s", got)
	}
	raw, err := cursorJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"a":"\u4e2d\u6587<&>","b":[1.0,2],"f":1e+16}` {
		t.Fatalf("cursor json = %s", raw)
	}
}

func TestAttachmentMetadataUnicodeMatchesPythonOracle(t *testing.T) {
	meta := attachmentMeta{
		FileID: "f1", LedgerID: "L1", FileName: "收据😀.png", MimeType: "image/png",
		SizeBytes: 42, SHA256: "abc", ResourceURI: "beecount://attachments/f1",
	}
	want := `{"file_id": "f1", "ledger_id": "L1", "file_name": "收据😀.png", "mime_type": "image/png", "size_bytes": 42, "sha256": "abc", "resource_uri": "beecount://attachments/f1"}`
	if got := formatAttachmentMetadata(meta); got != want {
		t.Fatalf("metadata = %s want %s", got, want)
	}
}
