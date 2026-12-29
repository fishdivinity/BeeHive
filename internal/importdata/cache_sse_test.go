package importdata

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func testTokenData() *ImportData {
	return &ImportData{
		SourceFormat: SourceGeneric,
		Headers:      []string{"类型", "金额", "时间", "分类"},
		Rows:         []ParsedRow{{RowNumber: 2, Cells: map[string]string{"类型": "支出", "金额": "35", "时间": "2024-05-01", "分类": "餐饮"}, RawLine: "支出,35,2024-05-01,餐饮"}},
		SuggestedMapping: ImportFieldMapping{
			TxType: new("类型"), Amount: new("金额"), HappenedAt: new("时间"), CategoryName: new("分类"),
			Tags: []string{}, StripCurrencySymbols: true,
		},
		ParseWarnings: []ParseWarning{},
	}
}

func TestTokenCacheLifecycleAndTTL(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 123456789, time.UTC)
	clock := func() time.Time { return now }
	cache := NewTokenCache(clock)
	t.Cleanup(cache.Close)
	data := testTokenData()
	mapping := data.SuggestedMapping
	target := new("led-ext-1")

	token, expiresAt, err := cache.SaveTokenData("u1", data, mapping, target, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^imp_[0-9a-f]{24}$`).MatchString(token) {
		t.Fatalf("token format = %q", token)
	}
	if expiresAt.Format(time.RFC3339) != "2026-08-12T12:30:00Z" {
		t.Fatalf("expiresAt = %s", expiresAt.Format(time.RFC3339Nano))
	}
	entry := cache.GetTokenData(token, "u1")
	if entry == nil || entry.UserID != "u1" || entry.DedupStrategy != "skip_duplicates" ||
		entry.TargetLedgerID == nil || *entry.TargetLedgerID != "led-ext-1" || len(entry.AutoTagNames) != 0 ||
		entry.Mapping.TxType == nil || *entry.Mapping.TxType != "类型" || entry.Data != data {
		t.Fatalf("entry = %+v", entry)
	}
	if cache.GetTokenData(token, "u2") != nil {
		t.Fatal("token must be user scoped")
	}
	// TTL 从创建时刻单调计：正好 30min 仍有效，超过 1ns 过期。
	now = now.Add(30 * time.Minute)
	if cache.GetTokenData(token, "u1") == nil {
		t.Fatal("at exactly TTL should still be valid")
	}
	now = now.Add(time.Nanosecond)
	if cache.GetTokenData(token, "u1") != nil {
		t.Fatal("after TTL should be expired")
	}

	// preview 的 expires_at 是当前时刻 +30min（去微秒），不续期 TTL。
	now = time.Date(2026, 8, 12, 13, 0, 0, 999999999, time.UTC)
	token2, _, err := cache.SaveTokenData("u1", data, mapping, nil, "skip_duplicates", []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 8, 12, 13, 10, 0, 500000000, time.UTC)
	if got := cache.ExpiresAtFor().Format(time.RFC3339); got != "2026-08-12T13:40:00Z" {
		t.Fatalf("preview expires = %s", got)
	}
	now = time.Date(2026, 8, 12, 13, 30, 0, 999999999, time.UTC) // created 13:00:00.999999999 + 30min → 仍有效
	if cache.GetTokenData(token2, "u1") == nil {
		t.Fatal("preview should not refresh TTL; still valid at boundary")
	}
	now = now.Add(time.Nanosecond)
	if cache.GetTokenData(token2, "u1") != nil {
		t.Fatal("preview should not extend TTL")
	}

	// 二次 upload 驱逐同 user 旧 token；不同 user 互不影响。
	now = time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC)
	t1, _, err := cache.SaveTokenData("u1", data, mapping, nil, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	t2, _, err := cache.SaveTokenData("u1", data, mapping, nil, "insert_all", nil)
	if err != nil {
		t.Fatal(err)
	}
	u2t, _, err := cache.SaveTokenData("u2", data, mapping, nil, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1 == t2 || cache.GetTokenData(t1, "u1") != nil {
		t.Fatalf("second upload must evict first: t1=%s t2=%s", t1, t2)
	}
	if cache.GetTokenData(t2, "u1") == nil || cache.GetTokenData(u2t, "u2") == nil {
		t.Fatal("new tokens should be valid")
	}
	// purge 过期项也会清 userActive。
	now = now.Add(30*time.Minute + time.Nanosecond)
	t3, _, err := cache.SaveTokenData("u1", data, mapping, nil, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cache.GetTokenData(t3, "u1") == nil {
		t.Fatal("new token after purge invalid")
	}
}

func TestTokenCacheUpdateConsumeCancel(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	cache := NewTokenCache(func() time.Time { return now })
	t.Cleanup(cache.Close)
	data := testTokenData()
	token, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, new("old"), "skip_duplicates", []string{"auto"})
	if err != nil {
		t.Fatal(err)
	}

	// UpdateToken：nil/未 set 字段保持；TargetSet=true 时可覆盖成空串/清空；AutoTagSet=true 可覆盖成 []。
	newMapping := ImportFieldMapping{TxType: new("新类型"), Tags: []string{"x"}, StripCurrencySymbols: false}
	updated := cache.UpdateToken(token, "u1", TokenUpdate{Mapping: &newMapping, TargetSet: true, TargetLedgerID: new(""), AutoTagSet: true, AutoTagNames: []string{}})
	if updated == nil || updated.Mapping.TxType == nil || *updated.Mapping.TxType != "新类型" ||
		updated.TargetLedgerID == nil || *updated.TargetLedgerID != "" || len(updated.AutoTagNames) != 0 || updated.DedupStrategy != "skip_duplicates" {
		t.Fatalf("updated = %+v", updated)
	}
	if cache.UpdateToken(token, "u2", TokenUpdate{DedupStrategy: new("insert_all")}) != nil {
		t.Fatal("other user update must fail")
	}
	// 只改 dedup，其余保持；TargetSet=true 且 nil 清空 target。
	up2 := cache.UpdateToken(token, "u1", TokenUpdate{DedupStrategy: new("insert_all"), TargetSet: true, TargetLedgerID: nil})
	if up2 == nil || up2.DedupStrategy != "insert_all" || up2.TargetLedgerID != nil || up2.Mapping.TxType == nil || *up2.Mapping.TxType != "新类型" || len(up2.AutoTagNames) != 0 {
		t.Fatalf("update2 = %+v", up2)
	}
	// 修改返回值不能改缓存（返回克隆）。
	up2.AutoTagNames = append(up2.AutoTagNames, "mut")
	*up2.Mapping.TxType = "mutated"
	check := cache.GetTokenData(token, "u1")
	if check.Mapping.TxType == nil || *check.Mapping.TxType != "新类型" || len(check.AutoTagNames) != 0 {
		t.Fatalf("entry mutated through returned copy: %+v", check)
	}
	// consume 归属不符返回 nil 且不删。
	if cache.ConsumeToken(token, "u2") != nil || cache.GetTokenData(token, "u1") == nil {
		t.Fatal("consume by wrong user must not delete")
	}
	// cancel 归属不符 false 且不删；本人 true。
	if cache.CancelToken(token, "u2") || cache.GetTokenData(token, "u1") == nil {
		t.Fatal("cancel by wrong user must not delete")
	}
	if !cache.CancelToken(token, "u1") || cache.CancelToken(token, "u1") {
		t.Fatal("cancel owner semantics wrong")
	}
	if cache.GetTokenData(token, "u1") != nil {
		t.Fatal("cancelled token still present")
	}
	// consume 成功后删除，再 consume 返回 nil。
	token2, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	consumed := cache.ConsumeToken(token2, "u1")
	if consumed == nil || consumed.UserID != "u1" || cache.GetTokenData(token2, "u1") != nil || cache.ConsumeToken(token2, "u1") != nil {
		t.Fatal("consume success semantics wrong")
	}
	// 取消后同 user 可保存新 token；ClearAll。
	token3, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, "skip_duplicates", nil)
	if err != nil {
		t.Fatal(err)
	}
	cache.ClearAll()
	if cache.GetTokenData(token3, "u1") != nil || cache.CancelToken(token3, "u1") {
		t.Fatal("ClearAll did not clear")
	}
	_ = now
}

func TestTokenCacheConcurrency(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	cache := NewTokenCache(func() time.Time { return now })
	t.Cleanup(cache.Close)
	data := testTokenData()
	token, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, "skip_duplicates", []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for range 50 {
				_ = cache.GetTokenData(token, "u1")
				_ = cache.UpdateToken(token, "u1", TokenUpdate{DedupStrategy: new("insert_all")})
				if i%5 == 0 {
					_ = cache.ExpiresAtFor()
				}
			}
		}(i)
	}
	wg.Wait()
	if cache.GetTokenData(token, "u1") == nil {
		t.Fatal("token should survive concurrent reads/updates")
	}
}

func TestSSEEventWireFormat(t *testing.T) {
	frame, err := StageEntityEvent("accounts", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if string(frame) != "event: stage\ndata: {\"stage\": \"accounts\", \"done\": 1, \"total\": 2}\n\n" {
		t.Fatalf("stage frame = %q", frame)
	}
	frame, _ = StageTransactionsEvent(100, 250, 3)
	if string(frame) != "event: stage\ndata: {\"stage\": \"transactions\", \"done\": 100, \"total\": 250, \"skipped\": 3}\n\n" {
		t.Fatalf("tx stage frame = %q", frame)
	}
	frame, _ = CompleteEvent(10, 2, 42)
	if string(frame) != "event: complete\ndata: {\"created_tx_count\": 10, \"skipped_count\": 2, \"new_change_id\": 42}\n\n" {
		t.Fatalf("complete frame = %q", frame)
	}
	// 预检 error：带 total_errors + raw_line 截 300 码点 + ensure_ascii=False。
	rawLine := strings.Repeat("长", 350)
	frame, _ = PreflightErrorEvent(ImportError{Code: "PARSE_INVALID_FIELD", RowNumber: 3, Message: "坏\"行", FieldName: new("金额"), RawLine: rawLine}, 5)
	want := "event: error\ndata: {\"code\": \"PARSE_INVALID_FIELD\", \"row_number\": 3, \"field_name\": \"金额\", \"message\": \"坏\\\"行\", \"raw_line\": \"" + strings.Repeat("长", 300) + "\", \"total_errors\": 5}\n\n"
	if string(frame) != want {
		t.Fatalf("preflight frame mismatch:\n%q\nwant\n%q", frame, want)
	}
	frame, _ = PreflightErrorEvent(ImportError{Code: "PARSE_MAPPING_INCOMPLETE", RowNumber: 0, Message: "m"}, 1)
	if !strings.Contains(string(frame), `"field_name": null`) || !strings.HasSuffix(string(frame), `"total_errors": 1}`+"\n\n") {
		t.Fatalf("preflight nil field = %q", frame)
	}
	// 运行期 error：无 total_errors。
	frame, _ = RuntimeErrorEvent("WRITE_TX_FAILED", 4, nil, "create transaction failed", strings.Repeat("x", 400))
	if strings.Contains(string(frame), "total_errors") ||
		!strings.HasPrefix(string(frame), "event: error\ndata: {\"code\": \"WRITE_TX_FAILED\", \"row_number\": 4, \"field_name\": null, \"message\": \"create transaction failed\", \"raw_line\": \"") ||
		strings.Count(string(frame), "x") != 300 {
		t.Fatalf("runtime error frame = %q", frame)
	}
	// 通用 SSEEvent + JSONObject 保序/转义/ensure_ascii=False。
	data := NewJSONObject().Set("type", "chunk").Set("text", "中文\"\\\n\t").Set("items", []string{"a", "b"}).Set("nested", NewJSONObject().Set("b", true).Set("a", nil)).Set("f", 1.5)
	frame, err = SSEEvent("custom", data)
	if err != nil {
		t.Fatal(err)
	}
	want = "event: custom\ndata: {\"type\": \"chunk\", \"text\": \"中文\\\"\\\\\\n\\t\", \"items\": [\"a\", \"b\"], \"nested\": {\"b\": true, \"a\": null}, \"f\": 1.5}\n\n"
	if string(frame) != want {
		t.Fatalf("custom frame = %q want %q", frame, want)
	}
	ascii, err := DumpPythonJSON(data, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ascii), `\u4e2d\u6587`) {
		t.Fatalf("ensure_ascii dump = %s", ascii)
	}
	// 校验控制字符的 \\u 小写转义，以及 map 键的默认排序。
	b, _ := DumpPythonJSON(map[string]any{"b": 1, "a": "\x01"}, false)
	if string(b) != `{"a": "\u0001", "b": 1}` {
		t.Fatalf("map dump = %s", b)
	}
	if _, err := DumpPythonJSON(struct{}{}, false); err == nil {
		t.Fatal("unsupported type should error")
	}
	// Python 3.13.17 oracle:
	// json.dumps({"type": "chunk", "text": "中文<&>\u2028😀", "f": 1.0, "n": 1e16}, ensure_ascii=...)。
	oracleData := NewJSONObject().Set("type", "chunk").Set("text", "中文<&>\u2028😀").Set("f", 1.0).Set("n", 1e16)
	utf8Dump, err := DumpPythonJSON(oracleData, false)
	if err != nil {
		t.Fatal(err)
	}
	if wantUTF8 := "{\"type\": \"chunk\", \"text\": \"中文<&>\u2028😀\", \"f\": 1.0, \"n\": 1e+16}"; string(utf8Dump) != wantUTF8 {
		t.Fatalf("oracle utf8 dump = %q want %q", utf8Dump, wantUTF8)
	}
	asciiDump, err := DumpPythonJSON(oracleData, true)
	if err != nil {
		t.Fatal(err)
	}
	if wantASCII := `{"type": "chunk", "text": "\u4e2d\u6587<&>\u2028\ud83d\ude00", "f": 1.0, "n": 1e+16}`; string(asciiDump) != wantASCII {
		t.Fatalf("oracle ascii dump = %q want %q", asciiDump, wantASCII)
	}
	// JSON 结构可被标准库解码。
	var parsed map[string]any
	body := strings.TrimSuffix(strings.TrimPrefix(string(frame), "event: custom\ndata: "), "\n\n")
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed["type"] != "chunk" {
		t.Fatalf("frame not valid json: %v %q", err, body)
	}
}
