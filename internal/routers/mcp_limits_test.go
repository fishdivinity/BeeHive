package routers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
)

func TestMCPUploadAttachmentOverFourMiB(t *testing.T) {
	env := newWriteTestEnv(t, func(cfg *config.Config) {
		cfg.AttachmentMaxUploadBytes = 8 << 20
	})
	token, _, _ := env.register("mcp-big@example.com", "web")
	status, _, raw := env.send(token, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": "BIGMCP", "ledger_name": "Big", "currency": "CNY", "month_start_day": 1,
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}
	status, patBody, raw := env.send(token, http.MethodPost, "/api/v1/profile/pats", map[string]any{
		"name": "big-upload", "scopes": []string{"mcp:read", "mcp:write"},
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create PAT = %d %s", status, raw)
	}
	pat, _ := patBody["token"].(string)
	if pat == "" {
		t.Fatalf("create PAT missing token: %s", raw)
	}
	// >4MiB 的文件使 base64 请求体超过 SDK 默认 4MiB 上限，但在配置限额内。
	data := bytes.Repeat([]byte("a"), (4<<20)+64*1024)
	payload := map[string]any{
		"jsonrpc": "2.0", "id": 21, "method": "tools/call",
		"params": map[string]any{
			"name": "upload_attachment",
			"arguments": map[string]any{
				"ledger_id":      "BIGMCP",
				"file_name":      "big.bin",
				"content_base64": base64.StdEncoding.EncodeToString(data),
			},
		},
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/mcp", bytes.NewReader(rawJSON))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+pat)
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("large MCP upload request: %v", err)
	}
	respRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("large MCP upload status = %d body=%s", resp.StatusCode, respRaw)
	}
	var doc map[string]any
	if err := json.Unmarshal(respRaw, &doc); err != nil {
		t.Fatalf("large MCP upload response not JSON: %s", respRaw)
	}
	result, _ := doc["result"].(map[string]any)
	if result == nil {
		t.Fatalf("large MCP upload missing result: %s", respRaw)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("large MCP upload failed: %s", respRaw)
	}
	structured, _ := result["structuredContent"].(map[string]any)
	if structured == nil || structured["size"] != float64(len(data)) || structured["file_id"] == "" {
		t.Fatalf("large MCP upload structuredContent = %v raw=%s", structured, respRaw)
	}
}
