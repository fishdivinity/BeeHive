package write

import "testing"

// 期望字节由本机 Python 3.13.17 json.dumps 生成（默认 ensure_ascii=True、
// 默认分隔符 ", " / ": "；map 来源在 Go 侧按键升序，期望按同序构造 dict）。
func TestProjectionAndWireJSONMatchPythonOracle(t *testing.T) {
	if got := TagSyncIDsJSON([]any{"tag_1", "标签"}); got != `["tag_1", "\u6807\u7b7e"]` {
		t.Fatalf("tagIds = %v", got)
	}
	if got := TagSyncIDsJSON([]any{}); got != nil {
		t.Fatalf("empty tagIds must stay NULL: %v", got)
	}
	if got := AttachmentsJSON([]any{map[string]any{"cloudFileId": "f1", "fileName": "收据😀.png"}}); got != `[{"cloudFileId": "f1", "fileName": "\u6536\u636e\ud83d\ude00.png"}]` {
		t.Fatalf("attachments = %v", got)
	}
	if got := AttachmentsJSON([]any{}); got != "[]" {
		t.Fatalf("empty attachments must stay []: %v", got)
	}
	if got := AttachmentsJSON(nil); got != nil {
		t.Fatalf("nil attachments must stay NULL: %v", got)
	}
	if got := encodeJSONColumn("中文<&>"); got != `"\u4e2d\u6587<&>"` {
		t.Fatalf("invalid JSON string column = %v", got)
	}
	if got := encodeJSONColumn(`{"raw": true}`); got != `{"raw": true}` {
		t.Fatalf("existing JSON string must be preserved: %v", got)
	}
	raw, err := encodeWirePayload(map[string]any{
		"amount": 12.0, "note": "中文<&>", "tags": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"amount": 12.0, "note": "\u4e2d\u6587<&>", "tags": []}` {
		t.Fatalf("wire payload = %s", raw)
	}
}
