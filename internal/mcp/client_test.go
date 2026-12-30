package mcp

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct {
	token string
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return http.DefaultTransport.RoundTrip(clone)
}

// TestSDKClientEndToEnd 用官方 Go SDK 客户端（真实 HTTP server，非 fake handler）走通
// initialize / ping / tools / resources / prompts / 错误路径。
func TestSDKClientEndToEnd(t *testing.T) {
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Handlers = map[string]ToolHandler{
			"list_ledgers": func(_ context.Context, call *ToolCall) (any, error) {
				return []map[string]any{{"id": "l1", "name": "Book", "user": call.Auth.UserID}}, nil
			},
			"get_active_ledger": func(context.Context, *ToolCall) (any, error) {
				return map[string]any{"id": "l1", "name": "Book"}, nil
			},
			"search": func(_ context.Context, call *ToolCall) (any, error) {
				if call.Arguments["q"] == "boom" {
					return nil, ValueError("search exploded")
				}
				return []map[string]any{{"sync_id": "tx1"}}, nil
			},
		}
		opts.Resources = resourceBackendFuncs{
			attachment: func(context.Context, *AuthContext, string) ([]byte, error) { return []byte{0, 1, 2, 255}, nil },
			exportCSV:  func(context.Context, *AuthContext, string) (string, error) { return "id,amount\n1,2\n", nil },
		}
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := sdk.NewClient(&sdk.Implementation{Name: "beehive-mcp-test", Version: "1.0.0"}, nil)
	transport := &sdk.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token: testPATWrite}},
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() { _ = session.Close() }()
	init := session.InitializeResult()
	if init == nil || init.ServerInfo == nil || init.ServerInfo.Name != ServerName {
		t.Fatalf("InitializeResult = %+v", init)
	}
	if init.ProtocolVersion == "" {
		t.Fatal("empty negotiated protocolVersion")
	}
	if err := session.Ping(ctx, nil); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) != 55 {
		t.Fatalf("ListTools count = %d want 55", len(tools.Tools))
	}
	if tools.Tools[0].Name != "list_ledgers" || tools.Tools[54].Name != "save_reconciliation_checkpoint" {
		t.Fatalf("tool order endpoints = %q/%q", tools.Tools[0].Name, tools.Tools[54].Name)
	}

	// 成功调用：list 结果（structuredContent {"result": [...]} + content JSON 文本）。
	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_ledgers", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool list_ledgers: %v", err)
	}
	if res.IsError {
		t.Fatalf("list_ledgers IsError: %+v", res)
	}
	wantSC := map[string]any{"result": []any{map[string]any{"id": "l1", "name": "Book", "user": "u1"}}}
	if !reflect.DeepEqual(res.StructuredContent, wantSC) {
		t.Fatalf("StructuredContent = %#v want %#v", res.StructuredContent, wantSC)
	}
	if len(res.Content) != 1 {
		t.Fatalf("Content len = %d", len(res.Content))
	}
	if tc, ok := res.Content[0].(*sdk.TextContent); !ok || !strings.Contains(tc.Text, `"name": "Book"`) {
		t.Fatalf("Content[0] = %#v", res.Content[0])
	}

	// 业务失败：isError 结果（不是协议错误）。
	fail, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "search", Arguments: map[string]any{"q": "boom"}})
	if err != nil {
		t.Fatalf("CallTool search boom returned protocol error: %v", err)
	}
	if !fail.IsError || len(fail.Content) != 1 {
		t.Fatalf("search failure = %+v", fail)
	}
	if tc, ok := fail.Content[0].(*sdk.TextContent); !ok || tc.Text != "Error executing tool search: search exploded" {
		t.Fatalf("failure text = %#v", fail.Content[0])
	}

	// 未知工具仍是 isError 结果。
	unknown, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "nope", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("unknown tool returned protocol error: %v", err)
	}
	if !unknown.IsError || len(unknown.Content) != 1 {
		t.Fatalf("unknown tool = %+v", unknown)
	}

	// 资源（resources）。
	templates, err := session.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatalf("ListResourceTemplates: %v", err)
	}
	if len(templates.ResourceTemplates) != 2 {
		t.Fatalf("resource templates = %d want 2", len(templates.ResourceTemplates))
	}
	att, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: "beecount://attachments/file-1"})
	if err != nil {
		t.Fatalf("ReadResource attachment: %v", err)
	}
	if len(att.Contents) != 1 || base64.StdEncoding.EncodeToString(att.Contents[0].Blob) != base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 255}) ||
		att.Contents[0].MIMEType != "application/octet-stream" {
		t.Fatalf("attachment resource = %+v", att.Contents)
	}
	exp, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: "beecount://exports/export-1"})
	if err != nil {
		t.Fatalf("ReadResource export: %v", err)
	}
	if len(exp.Contents) != 1 || exp.Contents[0].Text != "id,amount\n1,2\n" || exp.Contents[0].MIMEType != "text/csv" {
		t.Fatalf("export resource = %+v", exp.Contents)
	}

	// 提示词（prompts）。
	prompts, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	if len(prompts.Prompts) != 2 {
		t.Fatalf("prompts = %d want 2", len(prompts.Prompts))
	}
	gotPrompt, err := session.GetPrompt(ctx, &sdk.GetPromptParams{
		Name:      "monthly_review",
		Arguments: map[string]string{"ledger_id": "L1", "period": "2026-12"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if gotPrompt.Description != "Review spending, budget progress and recorded-source coverage for a month." ||
		len(gotPrompt.Messages) != 1 || gotPrompt.Messages[0].Role != sdk.Role("user") {
		t.Fatalf("prompt result = %+v", gotPrompt)
	}
	if tc, ok := gotPrompt.Messages[0].Content.(*sdk.TextContent); !ok || !strings.HasPrefix(tc.Text, "Review ledger L1, month 2026-12.") {
		t.Fatalf("prompt message content = %#v", gotPrompt.Messages[0].Content)
	}

	// 无效参数：isError 结果，不产生协议错误。
	invalid, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_transactions", Arguments: map[string]any{"limit": "abc"}})
	if err != nil {
		t.Fatalf("invalid params returned protocol error: %v", err)
	}
	if !invalid.IsError {
		t.Fatalf("invalid params should be isError: %+v", invalid)
	}
}
