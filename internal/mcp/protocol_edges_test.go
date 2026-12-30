package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestTransportEdgesMatchRecordedSDKBehavior 锁定兼容垫片后的传输层边界行为（对齐 FastMCP 1.27 golden；1.25→1.27 传输行为未变）。
// 仍保留的差异：GET 在 stateless 下 405（golden 1.27 同样会打开 SSE 流直到超时，计划按 stateless 无 SSE 处理）；
// PUT 在裸 handler 为 SDK 405，挂到 Fiber 后因只注册 6 条路由为 404。
func TestTransportEdgesMatchRecordedSDKBehavior(t *testing.T) {
	env := newProtocolEnv(t, nil)
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()
	ping := rpcRequest(40, "ping", nil)

	post := func(payload any, headers map[string]string) rawResponse {
		return doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, payload, headers)
	}

	// Accept：仅 JSON 也放行；仅 SSE/缺失/*/* → 406 JSON-RPC（golden）。
	if resp := post(ping, map[string]string{"Accept": "application/json"}); resp.status != http.StatusOK {
		t.Fatalf("Accept=application/json -> %d %q", resp.status, resp.text())
	}
	for _, accept := range []string{"text/event-stream", ""} {
		resp := post(ping, map[string]string{"Accept": accept})
		if resp.status != http.StatusNotAcceptable ||
			!strings.Contains(resp.text(), `"code":-32600`) ||
			!strings.Contains(resp.text(), "Not Acceptable: Client must accept application/json") {
			t.Fatalf("Accept=%q -> %d %q", accept, resp.status, resp.text())
		}
	}
	if resp := post(ping, map[string]string{"Accept": "*/*"}); resp.status != http.StatusNotAcceptable {
		t.Fatalf("Accept=*/* status = %d body=%s", resp.status, resp.text())
	}
	// Content-Type：text/plain → 400 纯文本；缺失按 JSON 处理 → 200。
	if resp := post(ping, map[string]string{"Content-Type": "text/plain"}); resp.status != http.StatusBadRequest ||
		strings.TrimSpace(resp.text()) != "Invalid Content-Type header" {
		t.Fatalf("Content-Type=text/plain -> %d %q", resp.status, resp.text())
	}
	if resp := post(ping, map[string]string{"Content-Type": ""}); resp.status != http.StatusOK {
		t.Fatalf("Content-Type missing -> %d %q", resp.status, resp.text())
	}
	// GET：stateless 不支持 SSE，405 + Allow: POST（不是通知通道）。
	getResp := doRaw(t, client, srv.URL, http.MethodGet, "/mcp", testPATRead, nil, nil)
	if getResp.status != http.StatusMethodNotAllowed || getResp.header.Get("Allow") != "POST" || strings.TrimSpace(getResp.text()) != "Method Not Allowed" {
		t.Fatalf("GET /mcp -> %d allow=%q body=%q", getResp.status, getResp.header.Get("Allow"), getResp.text())
	}
	getSSE := doRaw(t, client, srv.URL, http.MethodGet, "/mcp", testPATRead, nil, map[string]string{"Accept": "text/event-stream"})
	if getSSE.status != http.StatusMethodNotAllowed || strings.Contains(getSSE.header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET Accept SSE -> %d ct=%q", getSSE.status, getSSE.header.Get("Content-Type"))
	}
	// DELETE：无论有无会话头都是 405 JSON-RPC（golden）。
	del := doRaw(t, client, srv.URL, http.MethodDelete, "/mcp", testPATRead, nil, nil)
	if del.status != http.StatusMethodNotAllowed ||
		!strings.Contains(del.text(), "Method Not Allowed: Session termination not supported") {
		t.Fatalf("DELETE no session -> %d %q", del.status, del.text())
	}
	delSession := doRaw(t, client, srv.URL, http.MethodDelete, "/mcp", testPATRead, nil, map[string]string{"Mcp-Session-Id": "bogus"})
	if delSession.status != http.StatusMethodNotAllowed ||
		!strings.Contains(delSession.text(), "Session termination not supported") {
		t.Fatalf("DELETE with session -> %d %q", delSession.status, delSession.text())
	}
	// PUT：返回 405，Allow: POST。
	put := doRaw(t, client, srv.URL, http.MethodPut, "/mcp", testPATRead, ping, nil)
	if put.status != http.StatusMethodNotAllowed || put.header.Get("Allow") != "POST" {
		t.Fatalf("PUT -> %d allow=%q", put.status, put.header.Get("Allow"))
	}
	// 不支持的 MCP-Protocol-Version 头 → 400 JSON-RPC（列出全部支持版本）。
	badVersion := post(ping, map[string]string{"MCP-Protocol-Version": "1999-01-01"})
	if badVersion.status != http.StatusBadRequest ||
		!strings.Contains(badVersion.text(), "Bad Request: Unsupported protocol version: 1999-01-01. Supported versions: 2024-11-05, 2025-03-26, 2025-06-18, 2025-11-25") {
		t.Fatalf("bad protocol header -> %d %q", badVersion.status, badVersion.text())
	}
	if ok := post(ping, map[string]string{"MCP-Protocol-Version": "2025-06-18"}); ok.status != http.StatusOK {
		t.Fatalf("2025-06-18 protocol header -> %d %q", ok.status, ok.text())
	}
	// 未知方法：200 JSON-RPC -32602（FastMCP 形状）。
	unknownMethod := post(rpcRequest(30, "foo/bar", nil), nil)
	if unknownMethod.status != http.StatusOK || !strings.Contains(unknownMethod.text(), `"code":-32602`) ||
		!strings.Contains(unknownMethod.text(), "Invalid request parameters") || !strings.Contains(unknownMethod.text(), `"id":30`) {
		t.Fatalf("unknown method -> %d %q", unknownMethod.status, unknownMethod.text())
	}
	// 坏 JSON：400 JSON-RPC parse error。
	badJSON := post("{bad", nil)
	if badJSON.status != http.StatusBadRequest || !strings.Contains(badJSON.text(), `"code":-32700`) ||
		!strings.Contains(badJSON.text(), "Parse error") {
		t.Fatalf("bad JSON -> %d %q", badJSON.status, badJSON.text())
	}
	// batch：400 JSON-RPC -32602（FastMCP 1.27 同样拒绝 batch）。
	batch := post([]any{ping, rpcRequest(41, "tools/list", nil)}, nil)
	if batch.status != http.StatusBadRequest || !strings.Contains(batch.text(), `"code":-32602`) {
		t.Fatalf("batch status = %d body=%s", batch.status, batch.text())
	}
	// SDK handler 不校验路径：/other 与 /mcp 一样处理（对外路由只注册 6 条精确路径）。
	postOther := doRaw(t, client, srv.URL, http.MethodPost, "/other", testPATRead, ping, nil)
	if postOther.status != http.StatusOK {
		t.Fatalf("POST /other via raw handler -> %d", postOther.status)
	}
	_ = bytes.TrimSpace
}

// TestBodyLimitChunkedUnknownLength 验证没有 Content-Length（chunked/未知长度）时仍按上限拒绝。
func TestBodyLimitChunkedUnknownLength(t *testing.T) {
	env := newProtocolEnv(t, func(opts *Options) { opts.MaxRequestBytes = 256 })
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	// 隐藏长度：用普通 io.Reader 包装，使 NewRequest 的 ContentLength 未知。
	payload := `{"jsonrpc":"2.0","id":1,"method":"ping","pad":"` + strings.Repeat("x", 600) + `"}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/mcp", io.NopCloser(strings.NewReader(payload)))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testPATRead)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("chunked oversized request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), `"code":413`) {
		t.Fatalf("chunked oversized -> %d %s", resp.StatusCode, string(body))
	}
}

// TestNewValidationAndSetHandler 验证构造期拒绝未知 handler、缺少认证依赖，以及 SetHandler 注入。
func TestNewValidationAndSetHandler(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New with no store/authenticator should fail")
	}
	if _, err := New(Options{Authenticator: newFakeAuthenticator(), Handlers: map[string]ToolHandler{
		"not_a_tool": func(context.Context, *ToolCall) (any, error) { return nil, nil },
	}}); err == nil {
		t.Fatal("New with unknown handler name should fail")
	}
	svc, err := New(Options{Authenticator: newFakeAuthenticator()})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetHandler("nope", func(context.Context, *ToolCall) (any, error) { return nil, nil }); err == nil {
		t.Fatal("SetHandler unknown tool should fail")
	}
	if refs, ok := svc.ToolSpec("list_ledgers"); !ok || refs.Name != "list_ledgers" {
		t.Fatal("ToolSpec(list_ledgers) not found")
	}
	if !isReadTool("export_transactions") || isReadTool("create_transaction") {
		t.Fatal("isReadTool classification broken")
	}
	// 未注入 handler 的 tool 返回明确的未接线业务错误（isError 结果，不是协议错误）。
	if err := svc.SetHandler("list_ledgers", func(context.Context, *ToolCall) (any, error) {
		return []map[string]any{{"ok": true}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	ok := doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", testPATWrite, rpcRequest(1, "tools/call", map[string]any{
		"name": "list_ledgers", "arguments": map[string]any{},
	}), nil)
	if res := expectRPCResult(t, ok); res["isError"] == true {
		t.Fatalf("SetHandler result failed: %s", ok.text())
	}
	unwired := doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", testPATWrite, rpcRequest(2, "tools/call", map[string]any{
		"name": "get_active_ledger", "arguments": map[string]any{},
	}), nil)
	res := expectRPCResult(t, unwired)
	if res["isError"] != true || !strings.Contains(unwired.text(), "Error executing tool get_active_ledger: tool get_active_ledger is not wired in this build") {
		t.Fatalf("unwired tool result = %s", unwired.text())
	}
}
