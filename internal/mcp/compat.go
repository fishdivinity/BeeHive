package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// fastmcpCompat 在 Go SDK Streamable HTTP handler 外层补齐 FastMCP 1.27 golden 的传输层行为（1.25→1.27 传输行为未变）：
//   - Accept：必须显式接受 application/json（缺失/仅 SSE/*/* → 406 JSON-RPC）；仅 JSON 也放行；
//     通过校验后改写为同时接受 JSON 与 SSE 交给 SDK（json_response 模式不会返回 SSE）。
//   - Content-Type：缺失按 JSON 处理；非 application/json → 400 纯文本 "Invalid Content-Type header"。
//   - DELETE：始终 405 JSON-RPC（stateless 不支持会话终止）。
//   - 坏 JSON → 400 JSON-RPC -32700；batch → 400 JSON-RPC -32602；未知方法 → 200 JSON-RPC -32602。
//   - 不支持的 MCP-Protocol-Version 头 → 400 JSON-RPC -32600（含支持版本列表）。
func fastmcpCompat(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			writeJSONRPCError(w, http.StatusMethodNotAllowed, "server-error", -32600, "Method Not Allowed: Session termination not supported", nil)
			return
		}
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		if !acceptsJSON(r.Header.Get("Accept")) {
			writeJSONRPCError(w, http.StatusNotAcceptable, "server-error", -32600, "Not Acceptable: Client must accept application/json", nil)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil || !strings.EqualFold(mediaType, "application/json") {
				w.Header()["Content-Type"] = nil
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("Invalid Content-Type header"))
				return
			}
		} else {
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Accept", "application/json, text/event-stream")
		if version := strings.TrimSpace(r.Header.Get("Mcp-Protocol-Version")); version != "" {
			if !supportedProtocolVersion(version) {
				writeJSONRPCError(w, http.StatusBadRequest, "server-error", -32600,
					fmt.Sprintf("Bad Request: Unsupported protocol version: %s. Supported versions: 2024-11-05, 2025-03-26, 2025-06-18, 2025-11-25", version), nil)
				return
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONRPCError(w, http.StatusBadRequest, "server-error", -32700, "Parse error", nil)
			return
		}
		_ = r.Body.Close()
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 {
			var parsed any
			if err := json.Unmarshal(trimmed, &parsed); err != nil {
				writeJSONRPCError(w, http.StatusBadRequest, "server-error", -32700, "Parse error: "+err.Error(), nil)
				return
			}
			switch value := parsed.(type) {
			case []any:
				writeJSONRPCError(w, http.StatusBadRequest, "server-error", -32602, "Validation error: batch requests are not supported", nil)
				return
			case map[string]any:
				if method, ok := value["method"].(string); ok && method != "" && !knownRPCRequestMethod(method) {
					var id any = "server-error"
					if rawID, exists := value["id"]; exists && rawID != nil {
						id = rawID
					}
					writeJSONRPCError(w, http.StatusOK, id, -32602, "Invalid request parameters", "")
					return
				}
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

// acceptsJSON 判断 Accept 是否显式包含 application/json（不把 */* 当作可接受，与 golden 一致）。
func acceptsJSON(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if q, ok := params["q"]; ok && (q == "0" || q == "0.0" || q == "0.00" || q == "0.000") {
			continue
		}
		if strings.EqualFold(mediaType, "application/json") {
			return true
		}
	}
	return false
}

func supportedProtocolVersion(version string) bool {
	switch version {
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		return true
	}
	return false
}

// knownRPCRequestMethod 列出 FastMCP 1.25/1.27 可路由的方法；未知方法按上游返回 JSON-RPC -32602。
func knownRPCRequestMethod(method string) bool {
	switch method {
	case "initialize", "ping",
		"notifications/initialized", "notifications/cancelled", "notifications/progress",
		"tools/list", "tools/call",
		"resources/list", "resources/templates/list", "resources/read",
		"resources/subscribe", "resources/unsubscribe",
		"prompts/list", "prompts/get",
		"logging/setLevel", "completion/complete", "roots/list":
		return true
	}
	return false
}

// writeJSONRPCError 写 FastMCP 形状的 JSON-RPC 错误（id 可为字符串或数字；data 为空时省略）。
func writeJSONRPCError(w http.ResponseWriter, status int, id any, code int, message string, data any) {
	errObj := map[string]any{"code": code, "message": message}
	if data != nil {
		errObj["data"] = data
	}
	body := map[string]any{"jsonrpc": "2.0", "id": id, "error": errObj}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
