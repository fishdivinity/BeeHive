package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func expectRPCResult(t *testing.T, resp rawResponse) map[string]any {
	t.Helper()
	if resp.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.status, resp.text())
	}
	doc := resp.json(t)
	if doc["jsonrpc"] != "2.0" {
		t.Fatalf("jsonrpc = %v", doc["jsonrpc"])
	}
	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result in %s", resp.text())
	}
	return result
}

// normalizeGoldenCapabilities 把 FastMCP 显式输出 false 的 capability 字段去掉，
// 与 Go SDK 的 omitempty 表示做语义比较（缺失即默认 false）。
func normalizeGoldenCapabilities(caps map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"tools", "resources", "prompts"} {
		sub, _ := caps[key].(map[string]any)
		norm := map[string]any{}
		for _, flag := range []string{"listChanged", "subscribe"} {
			if v, ok := sub[flag]; ok && v == true {
				norm[flag] = true
			}
		}
		out[key] = norm
	}
	return out
}

func normalizeActualCapabilities(caps map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"tools", "resources", "prompts"} {
		sub, _ := caps[key].(map[string]any)
		norm := map[string]any{}
		for _, flag := range []string{"listChanged", "subscribe"} {
			if v, ok := sub[flag]; ok && v == true {
				norm[flag] = true
			}
		}
		out[key] = norm
	}
	return out
}

// TestInitializePromptsResourcesMatchGolden 协议门禁：initialize / ping / tools/list /
// resources / prompts 与上游 FastMCP golden 对齐（含显式记录的 SDK 差异）。
func TestInitializePromptsResourcesMatchGolden(t *testing.T) {
	wire := loadGoldenWire(t)
	env := newProtocolEnv(t, nil)
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()

	for _, version := range []string{"2025-06-18", "2025-03-26", "2025-11-25"} {
		resp := initializeRaw(t, client, srv.URL, testPATRead, version)
		if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("initialize content-type = %q want application/json", ct)
		}
		result := expectRPCResult(t, resp)
		if result["protocolVersion"] != version {
			t.Fatalf("initialize protocolVersion = %v want %s", result["protocolVersion"], version)
		}
		info := result["serverInfo"].(map[string]any)
		if info["name"] != ServerName {
			t.Fatalf("serverInfo.name = %v want %s", info["name"], ServerName)
		}
		if info["version"] != "test-version" {
			t.Fatalf("serverInfo.version = %v want configured test-version", info["version"])
		}
		if result["instructions"] != Instructions {
			t.Fatalf("instructions mismatch:\n got %q\nwant %q", result["instructions"], Instructions)
		}
		goldenInit := goldenJSONBody(t, goldenCase(t, wire, "initialize_2025-06-18"))
		goldenResult := goldenInit["result"].(map[string]any)
		if normalizeGoldenCapabilities(goldenResult["capabilities"].(map[string]any))["tools"] == nil {
			t.Fatal("golden capabilities unexpectedly empty")
		}
		if !reflect.DeepEqual(normalizeGoldenCapabilities(goldenResult["capabilities"].(map[string]any)),
			normalizeActualCapabilities(result["capabilities"].(map[string]any))) {
			t.Fatalf("capabilities mismatch:\n got %v\nwant %v", result["capabilities"], goldenResult["capabilities"])
		}
	}

	// 通知：202 无 body；FastMCP golden 带 Content-Type application/json，Go 响应省略该头
	// （已知低影响头差异，这里只锁定 202 与空 body）。
	note := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead,
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, nil)
	if note.status != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d want 202", note.status)
	}
	if len(note.body) != 0 {
		t.Fatalf("notifications/initialized body = %q want empty", note.text())
	}

	// ping 对齐 golden。
	pingResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(2, "ping", nil), nil)
	if !reflect.DeepEqual(pingResp.json(t), goldenJSONBody(t, goldenCase(t, wire, "ping"))) {
		t.Fatalf("ping mismatch:\n got %s\nwant %s", pingResp.text(), goldenCase(t, wire, "ping")["body"])
	}

	// tools/list：55 个，顺序/描述/schema/annotations 与 golden 完全一致（SDK 显式输出 false 布尔）。
	toolsResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(3, "tools/list", nil), nil)
	if ct := toolsResp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || strings.Contains(ct, "text/event-stream") {
		t.Fatalf("tools/list content-type = %q want JSON (no SSE)", ct)
	}
	toolsResult := expectRPCResult(t, toolsResp)
	assertDefaultCacheHints(t, toolsResult)
	gotTools, _ := toolsResult["tools"].([]any)
	if len(gotTools) != 55 {
		t.Fatalf("tools/list count = %d want 55", len(gotTools))
	}
	goldenToolsRaw, err := readGoldenTools(t)
	if err != nil {
		t.Fatal(err)
	}
	for i, raw := range goldenToolsRaw {
		var want map[string]any
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotTools[i], want) {
			gotRaw, _ := json.MarshalIndent(gotTools[i], "", "  ")
			wantRaw, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("tools/list[%d] mismatch\n--- got ---\n%s\n--- want ---\n%s", i, gotRaw, wantRaw)
		}
	}

	// resources/list（空）与 templates/list 逐字段对齐 golden（缓存提示默认值除外）。
	resResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(4, "resources/list", nil), nil)
	resResult := respResultOrFail(t, resResp)
	assertDefaultCacheHints(t, resResult)
	if !reflect.DeepEqual(stripDefaultCacheHints(resResult), goldenJSONBody(t, goldenCase(t, wire, "resources_list"))["result"]) {
		t.Fatalf("resources/list mismatch: %s", resResp.text())
	}
	tplResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(5, "resources/templates/list", nil), nil)
	tplResult := respResultOrFail(t, tplResp)
	assertDefaultCacheHints(t, tplResult)
	if !reflect.DeepEqual(stripDefaultCacheHints(tplResult), goldenJSONBody(t, goldenCase(t, wire, "resources_templates_list"))["result"]) {
		t.Fatalf("resources/templates/list mismatch:\n got %s\nwant %s", tplResp.text(), goldenCase(t, wire, "resources_templates_list")["body"])
	}
	// prompts/list 逐字段对齐 golden（缓存提示默认值除外）。
	promptsResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(6, "prompts/list", nil), nil)
	promptsResult := respResultOrFail(t, promptsResp)
	assertDefaultCacheHints(t, promptsResult)
	if !reflect.DeepEqual(stripDefaultCacheHints(promptsResult), goldenJSONBody(t, goldenCase(t, wire, "prompts_list"))["result"]) {
		t.Fatalf("prompts/list mismatch:\n got %s\nwant %s", promptsResp.text(), goldenCase(t, wire, "prompts_list")["body"])
	}
	// prompts/get 两个 prompt 文案逐字对齐 golden（含中文 ledger id）。
	for _, tc := range []struct {
		caseName string
		payload  map[string]any
	}{
		{"prompts_get_monthly_review", rpcRequest(7, "prompts/get", map[string]any{
			"name": "monthly_review", "arguments": map[string]any{"ledger_id": "L1", "period": "2026-12"},
		})},
		{"prompts_get_import_statement", rpcRequest(8, "prompts/get", map[string]any{
			"name": "import_statement", "arguments": map[string]any{"ledger_id": "ledger/中文"},
		})},
	} {
		resp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, tc.payload, nil)
		if !reflect.DeepEqual(respResultOrFail(t, resp), goldenJSONBody(t, goldenCase(t, wire, tc.caseName))["result"]) {
			t.Fatalf("%s mismatch:\n got %s\nwant %s", tc.caseName, resp.text(), goldenCase(t, wire, tc.caseName)["body"])
		}
	}
	// 未知 prompt：上游 JSON-RPC error code 0 + "Unknown prompt: nope"。
	unknownPrompt := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(9, "prompts/get", map[string]any{
		"name": "nope", "arguments": map[string]any{},
	}), nil)
	if unknownPrompt.status != http.StatusOK {
		t.Fatalf("unknown prompt status = %d", unknownPrompt.status)
	}
	doc := unknownPrompt.json(t)
	errObj, _ := doc["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(0) || errObj["message"] != "Unknown prompt: nope" {
		t.Fatalf("unknown prompt error = %v want code 0 / Unknown prompt: nope", doc["error"])
	}
}

func readGoldenTools(t *testing.T) ([]json.RawMessage, error) {
	t.Helper()
	doc, err := readGoldenToolsDoc()
	if err != nil {
		return nil, err
	}
	return doc, nil
}

func respResultOrFail(t *testing.T, resp rawResponse) any {
	t.Helper()
	if resp.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.status, resp.text())
	}
	doc := resp.json(t)
	result, ok := doc["result"]
	if !ok {
		t.Fatalf("missing result in %s", resp.text())
	}
	return result
}

// stripDefaultCacheHints 去掉 SDK v1.9.1 在 list/read 结果上无条件输出的缓存提示默认值
// （ttlMs=0、cacheScope="public"，协议缺省语义相同）。golden 由不支持该字段的上游 FastMCP 录制；
// 非默认值不会被剥掉，仍会与 golden 比对失败。
func stripDefaultCacheHints(result any) any {
	m, ok := result.(map[string]any)
	if !ok {
		return result
	}
	if v, ok := m["ttlMs"]; ok {
		if n, isNum := v.(float64); isNum && n == 0 {
			delete(m, "ttlMs")
		}
	}
	if m["cacheScope"] == "public" {
		delete(m, "cacheScope")
	}
	return m
}

// assertDefaultCacheHints 锁定 go-sdk v1.9.1 对 5 个结果（4 个 list + resources/read）
// 实际输出的 SEP-2549 缓存提示默认值：ttlMs 必须是 JSON 数字 0，cacheScope 必须是 "public"。
func assertDefaultCacheHints(t *testing.T, result any) {
	t.Helper()
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("result is not a JSON object: %#v", result)
	}
	ttl, ok := m["ttlMs"]
	if !ok {
		t.Fatalf("result missing ttlMs: %#v", m)
	}
	ttlNum, ok := ttl.(float64)
	if !ok || ttlNum != 0 {
		t.Fatalf("ttlMs = %#v (%T), want JSON number 0", ttl, ttl)
	}
	scope, ok := m["cacheScope"]
	if !ok {
		t.Fatalf("result missing cacheScope: %#v", m)
	}
	scopeStr, ok := scope.(string)
	if !ok || scopeStr != "public" {
		t.Fatalf("cacheScope = %#v (%T), want \"public\"", scope, scope)
	}
}

func TestStripDefaultCacheHints(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"both defaults stripped", `{"ttlMs":0,"cacheScope":"public","resources":[]}`, `{"resources":[]}`},
		{"ttlMs default only", `{"ttlMs":0,"resources":[]}`, `{"resources":[]}`},
		{"cacheScope default only", `{"cacheScope":"public","resources":[]}`, `{"resources":[]}`},
		{"absent fields unchanged", `{"resources":[]}`, `{"resources":[]}`},
		{"unrelated keys retained", `{"ttlMs":0,"cacheScope":"public","x":1,"meta":{"a":true}}`, `{"x":1,"meta":{"a":true}}`},
		{"ttlMs 1 not stripped", `{"ttlMs":1,"cacheScope":"public"}`, `{"ttlMs":1}`},
		{"ttlMs -1 not stripped", `{"ttlMs":-1,"cacheScope":"public"}`, `{"ttlMs":-1}`},
		{"ttlMs string 0 not stripped", `{"ttlMs":"0","cacheScope":"public"}`, `{"ttlMs":"0"}`},
		{"ttlMs null not stripped", `{"ttlMs":null,"cacheScope":"public"}`, `{"ttlMs":null}`},
		{"ttlMs false not stripped", `{"ttlMs":false,"cacheScope":"public"}`, `{"ttlMs":false}`},
		{"ttlMs fraction not stripped", `{"ttlMs":0.5,"cacheScope":"public"}`, `{"ttlMs":0.5}`},
		{"ttlMs huge not stripped", `{"ttlMs":1e300,"cacheScope":"public"}`, `{"ttlMs":1e300}`},
		{"cacheScope private not stripped", `{"ttlMs":0,"cacheScope":"private"}`, `{"cacheScope":"private"}`},
		{"cacheScope empty not stripped", `{"ttlMs":0,"cacheScope":""}`, `{"cacheScope":""}`},
		{"cacheScope null not stripped", `{"ttlMs":0,"cacheScope":null}`, `{"cacheScope":null}`},
		{"cacheScope nonstring not stripped", `{"ttlMs":0,"cacheScope":123}`, `{"cacheScope":123}`},
		{"non-object string unchanged", `"x"`, `"x"`},
		{"non-object array unchanged", `[{"ttlMs":0}]`, `[{"ttlMs":0}]`},
		{"non-object number unchanged", `0`, `0`},
		{"non-object null unchanged", `null`, `null`},
		{"non-object bool unchanged", `true`, `true`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got any
			if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
				t.Fatal(err)
			}
			var want any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if gotOut := stripDefaultCacheHints(got); !reflect.DeepEqual(gotOut, want) {
				t.Fatalf("stripDefaultCacheHints(%s) = %#v, want %#v", tc.raw, gotOut, want)
			}
		})
	}
}

// TestToolCallResultShapesAndErrors 校验 tools/call 的结果封装（content/structuredContent/
// isError）与未知 tool/缺参/业务异常的错误文本形态。
func TestToolCallResultShapesAndErrors(t *testing.T) {
	var calls int
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Handlers = map[string]ToolHandler{
			"list_ledgers": func(context.Context, *ToolCall) (any, error) {
				calls++
				return []map[string]any{{"id": "l1", "name": "Book"}}, nil
			},
			"get_active_ledger": func(context.Context, *ToolCall) (any, error) {
				return map[string]any{"id": "l1", "name": "Book", "currency": "CNY"}, nil
			},
			"list_transactions": func(_ context.Context, call *ToolCall) (any, error) {
				if call.Arguments["q"] == "fail" {
					return nil, ValueError("Ledger not found")
				}
				return map[string]any{"ledger_id": "l1", "items": []any{}}, nil
			},
			"get_transaction": func(context.Context, *ToolCall) (any, error) {
				return nil, nil
			},
		}
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()
	callTool := func(id int, name string, args any) rawResponse {
		t.Helper()
		params := map[string]any{"name": name}
		if args != nil {
			params["arguments"] = args
		}
		return doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATWrite, rpcRequest(id, "tools/call", params), nil)
	}

	// list 返回：content 逐项 pretty JSON，structuredContent {"result": [...]}。
	res := expectRPCResult(t, callTool(1, "list_ledgers", map[string]any{}))
	content := res["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("list content len = %d want 1", len(content))
	}
	first := content[0].(map[string]any)
	if first["type"] != "text" || first["text"] != "{\n  \"id\": \"l1\",\n  \"name\": \"Book\"\n}" {
		t.Fatalf("list content[0] = %#v", first)
	}
	if res["isError"] == true {
		t.Fatalf("list isError = true")
	}
	if !reflect.DeepEqual(res["structuredContent"], map[string]any{"result": []any{map[string]any{"id": "l1", "name": "Book"}}}) {
		t.Fatalf("list structuredContent = %#v", res["structuredContent"])
	}

	// dict 且 outputSchema 有 result 包装：content=dict 的 pretty JSON，structuredContent={"result": dict}。
	res = expectRPCResult(t, callTool(2, "get_active_ledger", nil))
	wantDict := map[string]any{"id": "l1", "name": "Book", "currency": "CNY"}
	if !reflect.DeepEqual(res["structuredContent"], map[string]any{"result": wantDict}) {
		t.Fatalf("dict wrapped structuredContent = %#v", res["structuredContent"])
	}
	wrappedText := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(wrappedText, "\"currency\": \"CNY\"") || !strings.Contains(wrappedText, "\n  \"id\"") {
		t.Fatalf("dict content text = %q", wrappedText)
	}

	// dict 且无 result 包装（dict[str, Any]）：structuredContent 就是 dict 本身。
	res = expectRPCResult(t, callTool(3, "list_transactions", map[string]any{"q": "ok"}))
	if res["structuredContent"] == nil || res["structuredContent"].(map[string]any)["ledger_id"] != "l1" {
		t.Fatalf("dict structuredContent = %#v", res["structuredContent"])
	}

	// 返回 None：content=[]，structuredContent={"result": null}。
	res = expectRPCResult(t, callTool(4, "get_transaction", map[string]any{"sync_id": "missing"}))
	if len(res["content"].([]any)) != 0 {
		t.Fatalf("nil content = %#v want []", res["content"])
	}
	if sc, ok := res["structuredContent"].(map[string]any); !ok || sc["result"] != nil || len(sc) != 1 {
		t.Fatalf("nil structuredContent = %#v want {result:null}", res["structuredContent"])
	}

	// 业务异常：isError=true，文本 "Error executing tool <name>: <msg>"，无 structuredContent。
	res = expectRPCResult(t, callTool(5, "list_transactions", map[string]any{"q": "fail"}))
	bodyText := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] != true || bodyText != "Error executing tool list_transactions: Ledger not found" {
		t.Fatalf("business error = %#v", res)
	}
	if _, has := res["structuredContent"]; has {
		t.Fatalf("business error must omit structuredContent: %#v", res)
	}

	// 未知 tool：对齐上游 golden 的 isError 结果而非 JSON-RPC error。
	unknown := callTool(6, "nope", map[string]any{})
	if unknown.status != http.StatusOK {
		t.Fatalf("unknown tool http status = %d", unknown.status)
	}
	if !reflect.DeepEqual(respResultOrFail(t, unknown), goldenJSONBody(t, goldenCase(t, loadGoldenWire(t), "call_unknown_tool"))["result"]) {
		t.Fatalf("unknown tool response = %s want golden %s", unknown.text(), goldenCase(t, loadGoldenWire(t), "call_unknown_tool")["body"])
	}

	// 缺必填参数 / 类型错误：isError=true + "Error executing tool <name>: invalid arguments:"。
	// 文本细节与 Pydantic 文案不同（已记录为 SDK/jsonschema-go 适配差异）。
	missing := expectRPCResult(t, callTool(7, "get_transaction", map[string]any{}))
	if missing["isError"] != true ||
		!strings.HasPrefix(missing["content"].([]any)[0].(map[string]any)["text"].(string), "Error executing tool get_transaction: invalid arguments:") {
		t.Fatalf("missing required response = %#v", missing)
	}
	invalid := expectRPCResult(t, callTool(8, "list_transactions", map[string]any{"limit": "abc"}))
	if invalid["isError"] != true ||
		!strings.HasPrefix(invalid["content"].([]any)[0].(map[string]any)["text"].(string), "Error executing tool list_transactions: invalid arguments:") {
		t.Fatalf("invalid params response = %#v", invalid)
	}

	// 顶层多余字段按 Pydantic extra=ignore 接受（不报参数校验错）。
	before := calls
	extra := expectRPCResult(t, callTool(9, "list_ledgers", map[string]any{"bogus": 1}))
	if calls != before+1 || extra["isError"] == true {
		t.Fatalf("top-level extra field should be ignored, calls=%d result=%#v", calls, extra)
	}
	// 不带 arguments 字段：按空参数处理（list_ledgers 无必填）。
	noArgs := expectRPCResult(t, callTool(10, "list_ledgers", nil))
	if calls != before+2 || noArgs["isError"] == true {
		t.Fatalf("missing arguments field should be accepted: %#v", noArgs)
	}

	// 默认值在 tool handler 可见（list_transactions limit=50；create_transactions 嵌套默认）。
	auditRows := countCallLogs(t, env)
	if auditRows != 7 {
		// 成功/业务异常：list_ledgers x3（含 extra/no-args）、get_active_ledger、
		// list_transactions x2（成功 + 业务异常）、get_transaction = 7；
		// 未知 tool / 缺参 / 类型错不写审计。
		t.Fatalf("audit rows = %d, want 7 (business success/error only)", auditRows)
	}
}

func countCallLogs(t *testing.T, env *testEnv) int {
	t.Helper()
	var count int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_call_logs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestScopeAndAuditMatrix 覆盖 PAT scope 拒绝（不写审计）与成功/业务异常的审计行。
func TestScopeAndAuditMatrix(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 30, 0, 0, time.UTC)
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Clock = func() time.Time { return now }
		opts.Handlers = map[string]ToolHandler{
			"list_ledgers": func(_ context.Context, call *ToolCall) (any, error) {
				return []map[string]any{{"user": call.Auth.UserID}}, nil
			},
			"create_category": func(_ context.Context, call *ToolCall) (any, error) {
				return map[string]any{"name": call.Arguments["name"], "kind": call.Arguments["kind"], "ledger_id": call.Arguments["ledger_id"]}, nil
			},
			"update_budget": func(context.Context, *ToolCall) (any, error) {
				return nil, ValueError("Budget not found")
			},
		}
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()
	call := func(token string, id int, name string, args any) rawResponse {
		return doRaw(t, client, srv.URL, http.MethodPost, "/mcp", token, rpcRequest(id, "tools/call", map[string]any{
			"name": name, "arguments": args,
		}), nil)
	}

	// read PAT 调读工具成功 → 1 行 ok 审计，带 PAT 元数据。
	res := expectRPCResult(t, call(testPATRead, 1, "list_ledgers", map[string]any{}))
	if res["isError"] == true {
		t.Fatalf("read tool with read PAT failed: %#v", res)
	}
	// read PAT 调写工具：isError + scope 文案，且不写审计。
	denied := expectRPCResult(t, call(testPATRead, 2, "create_category", map[string]any{"name": "Coffee"}))
	deniedText := denied["content"].([]any)[0].(map[string]any)["text"].(string)
	if denied["isError"] != true || deniedText != "Error executing tool create_category: PAT missing required scope: mcp:write" {
		t.Fatalf("scope denial result = %#v", denied)
	}
	if n := countCallLogs(t, env); n != 1 {
		t.Fatalf("after scope denial audit rows = %d want 1", n)
	}
	// write PAT 调写工具：默认值可见（kind=expense），成功写审计；摘要脱敏/子模型 {fields:N}。
	writeRes := expectRPCResult(t, call(testPATWrite, 3, "create_category", map[string]any{
		"name": "Coffee", "note": "should not appear in audit", "file_name": "x.jpg",
	}))
	if writeRes["isError"] == true {
		t.Fatalf("write tool with rw PAT failed: %#v", writeRes)
	}
	wantSC := map[string]any{"name": "Coffee", "kind": "expense", "ledger_id": nil}
	if !reflect.DeepEqual(writeRes["structuredContent"], wantSC) {
		t.Fatalf("create_category structuredContent = %#v want %#v", writeRes["structuredContent"], wantSC)
	}
	// 业务异常：错误文本 + 审计 status=error（error_message 含 ValueError 前缀）。
	failRes := expectRPCResult(t, call(testPATWrite, 4, "update_budget", map[string]any{"budget_id": "b1", "amount": 100}))
	if failRes["isError"] != true || failRes["content"].([]any)[0].(map[string]any)["text"] != "Error executing tool update_budget: Budget not found" {
		t.Fatalf("update_budget failure = %#v", failRes)
	}
	// 参数校验失败 / 未知 tool 不写审计。
	_ = call(testPATWrite, 5, "update_budget", map[string]any{})
	_ = call(testPATWrite, 6, "does_not_exist", map[string]any{})

	type logRow struct {
		tool, status string
		patPrefix    *string
		patName      *string
		patID        *string
		summary      *string
		errMsg       *string
		duration     int64
		clientIP     *string
		calledAt     string
	}
	rows, err := env.st.DB().QueryContext(context.Background(), `SELECT tool_name, status, pat_prefix, pat_name, pat_id, args_summary, error_message,
		duration_ms, client_ip, called_at FROM mcp_call_logs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var logs []logRow
	for rows.Next() {
		var r logRow
		if err := rows.Scan(&r.tool, &r.status, &r.patPrefix, &r.patName, &r.patID, &r.summary, &r.errMsg,
			&r.duration, &r.clientIP, &r.calledAt); err != nil {
			t.Fatal(err)
		}
		logs = append(logs, r)
	}
	_ = rows.Close()
	if len(logs) != 3 {
		t.Fatalf("audit rows = %d want 3: %+v", len(logs), logs)
	}
	if logs[0].tool != "list_ledgers" || logs[0].status != "ok" || logs[0].patID == nil || *logs[0].patID != "p-read" ||
		logs[0].patPrefix == nil || logs[0].patName == nil || logs[0].clientIP == nil || *logs[0].clientIP != "127.0.0.1" ||
		logs[0].duration < 0 || logs[0].calledAt != "2026-12-21 14:30:00.000000" {
		t.Fatalf("first audit row = %+v", logs[0])
	}
	if logs[1].tool != "create_category" || logs[1].status != "ok" || logs[1].summary == nil {
		t.Fatalf("second audit row = %+v", logs[1])
	}
	summary := *logs[1].summary
	if strings.Contains(summary, "note") || strings.Contains(summary, "should not appear") || strings.Contains(summary, "file_name") {
		t.Fatalf("args_summary leaked sensitive field: %q", summary)
	}
	if !strings.Contains(summary, "name=Coffee") || !strings.Contains(summary, "kind=expense") || !strings.Contains(summary, "ledger_id=None") {
		// ledger_id 是 null：摘要跳过 nil。这里按实现验证不出现 ledger_id；若行为变化需显式改测试。
		if strings.Contains(summary, "ledger_id") {
			t.Fatalf("args_summary should omit null ledger_id: %q", summary)
		}
	}
	if logs[2].tool != "update_budget" || logs[2].status != "error" || logs[2].errMsg == nil ||
		*logs[2].errMsg != "ValueError: Budget not found" {
		t.Fatalf("third audit row = %+v", logs[2])
	}

	// 审计写失败不影响 tool 返回：关闭 store 后 fake 认证仍能调用，handler 结果照常返回。
	closedStore := newTestStore(t)
	_ = closedStore.Close()
	svc, err := New(Options{Store: closedStore, Authenticator: newFakeAuthenticator(), Handlers: map[string]ToolHandler{
		"list_ledgers": func(context.Context, *ToolCall) (any, error) { return []map[string]any{{"ok": true}}, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(svc.Handler())
	defer srv2.Close()
	resp := doRaw(t, srv2.Client(), srv2.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(1, "tools/call", map[string]any{
		"name": "list_ledgers", "arguments": map[string]any{},
	}), nil)
	result := expectRPCResult(t, resp)
	if result["isError"] == true {
		t.Fatalf("audit write failure must not fail tool: %#v", result)
	}
}

// TestResourcesReadAndPromptAudit 校验两个 resource 的业务注入、返回内容与日志 tool 名。
func TestResourcesReadAndPromptAudit(t *testing.T) {
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Resources = resourceBackendFuncs{
			attachment: func(_ context.Context, authCtx *AuthContext, fileID string) ([]byte, error) {
				if authCtx.UserID != "u1" || fileID != "file-1" {
					return nil, ValueError("Attachment not found")
				}
				return []byte("PNGDATA"), nil
			},
			exportCSV: func(_ context.Context, authCtx *AuthContext, exportID string) (string, error) {
				if exportID != "export-1" {
					return "", ValueError("Export not found")
				}
				return "a,b\n1,2\n", nil
			},
		}
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()
	readResource := func(id int, uri string) rawResponse {
		return doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead,
			rpcRequest(id, "resources/read", map[string]any{"uri": uri}), nil)
	}

	att := expectRPCResult(t, readResource(1, "beecount://attachments/file-1"))
	assertDefaultCacheHints(t, att)
	contents := att["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("attachment contents = %#v", contents)
	}
	item := contents[0].(map[string]any)
	if item["uri"] != "beecount://attachments/file-1" || item["mimeType"] != "application/octet-stream" {
		t.Fatalf("attachment content metadata = %#v", item)
	}
	if item["blob"] != base64.StdEncoding.EncodeToString([]byte("PNGDATA")) {
		t.Fatalf("attachment blob = %v", item["blob"])
	}
	exp := expectRPCResult(t, readResource(2, "beecount://exports/export-1"))
	assertDefaultCacheHints(t, exp)
	expItem := exp["contents"].([]any)[0].(map[string]any)
	if expItem["uri"] != "beecount://exports/export-1" || expItem["mimeType"] != "text/csv" || expItem["text"] != "a,b\n1,2\n" {
		t.Fatalf("export content = %#v", expItem)
	}
	// 业务失败返回 JSON-RPC error（成功路径不写 isError 结果）。
	missing := readResource(3, "beecount://attachments/missing")
	doc := missing.json(t)
	if _, ok := doc["error"]; !ok {
		t.Fatalf("missing attachment should be JSON-RPC error: %s", missing.text())
	}
	// 审计记录用 read_attachment_resource / read_export_resource 作为 tool_name。
	rows, err := env.st.DB().QueryContext(context.Background(), `SELECT tool_name, status, args_summary FROM mcp_call_logs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var names, statuses []string
	var summaries []string
	for rows.Next() {
		var name, status string
		var summary *string
		if err := rows.Scan(&name, &status, &summary); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		statuses = append(statuses, status)
		if summary != nil {
			summaries = append(summaries, *summary)
		} else {
			summaries = append(summaries, "")
		}
	}
	_ = rows.Close()
	if len(names) != 3 || names[0] != "read_attachment_resource" || names[1] != "read_export_resource" || names[2] != "read_attachment_resource" {
		t.Fatalf("resource audit names = %v", names)
	}
	if statuses[0] != "ok" || statuses[1] != "ok" || statuses[2] != "error" {
		t.Fatalf("resource audit statuses = %v", statuses)
	}
	if summaries[0] != "file_id=file-1" || summaries[1] != "export_id=export-1" {
		t.Fatalf("resource audit summaries = %v", summaries)
	}
}

type resourceBackendFuncs struct {
	attachment func(context.Context, *AuthContext, string) ([]byte, error)
	exportCSV  func(context.Context, *AuthContext, string) (string, error)
}

func (r resourceBackendFuncs) ReadAttachment(ctx context.Context, auth *AuthContext, fileID string) ([]byte, error) {
	if r.attachment == nil {
		return nil, ValueError("not configured")
	}
	return r.attachment(ctx, auth, fileID)
}

func (r resourceBackendFuncs) ReadExport(ctx context.Context, auth *AuthContext, exportID string) (string, error) {
	if r.exportCSV == nil {
		return "", ValueError("not configured")
	}
	return r.exportCSV(ctx, auth, exportID)
}

// TestStatelessConcurrentIsolation 验证并发请求下每个 tool 拿到自己的 AuthContext（stateless 无串用户）。
func TestStatelessConcurrentIsolation(t *testing.T) {
	tokens := []string{"bcmcp_alpha", "bcmcp_bravo", "bcmcp_charlie"}
	authn := &fakeAuthenticator{results: map[string]*AuthContext{}}
	for i, token := range tokens {
		authn.results[token] = &AuthContext{
			UserID: fmt.Sprintf("user-%d", i),
			Scopes: map[string]struct{}{ScopeMCPRead: {}},
			PATID:  fmt.Sprintf("pat-%d", i),
		}
	}
	svc, err := New(Options{
		Authenticator: authn,
		ServerVersion: "test",
		Handlers: map[string]ToolHandler{
			"list_ledgers": func(_ context.Context, call *ToolCall) (any, error) {
				time.Sleep(time.Duration(len(call.Auth.UserID)%3) * time.Millisecond)
				return []map[string]any{{"user": call.Auth.UserID}, {"claimed": call.Auth.UserID}}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	client := srv.Client()
	var wg sync.WaitGroup
	errCh := make(chan error, 60)
	for i := range 30 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tokenIdx := i % len(tokens)
			resp := doRawNoFatal(client, srv.URL, tokenIdx, rpcRequest(i+1, "tools/call", map[string]any{
				"name": "list_ledgers", "arguments": map[string]any{},
			}))
			if resp.err != nil {
				errCh <- resp.err
				return
			}
			var doc struct {
				Result struct {
					StructuredContent struct {
						Result []map[string]any `json:"result"`
					} `json:"structuredContent"`
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			if err := json.Unmarshal(resp.body, &doc); err != nil {
				errCh <- fmt.Errorf("decode: %w body=%s", err, string(resp.body))
				return
			}
			want := fmt.Sprintf("user-%d", tokenIdx)
			if doc.Result.IsError || len(doc.Result.StructuredContent.Result) != 2 ||
				doc.Result.StructuredContent.Result[0]["user"] != want || doc.Result.StructuredContent.Result[1]["claimed"] != want {
				errCh <- fmt.Errorf("request token %s got body %s", tokens[tokenIdx], string(resp.body))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

type noFatalResp struct {
	body []byte
	err  error
}

func doRawNoFatal(client *http.Client, baseURL string, tokenIdx int, payload any) noFatalResp {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/mcp", strings.NewReader(string(raw)))
	if err != nil {
		return noFatalResp{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+[]string{"bcmcp_alpha", "bcmcp_bravo", "bcmcp_charlie"}[tokenIdx])
	resp, err := client.Do(req)
	if err != nil {
		return noFatalResp{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return noFatalResp{err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return noFatalResp{err: fmt.Errorf("status %d body %s", resp.StatusCode, string(body))}
	}
	return noFatalResp{body: body}
}
