package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPAcceptsRequestAboveSDKDefaultWithReadOnlyPAT(t *testing.T) {
	env := newProtocolEnv(t, func(opts *Options) {
		opts.MaxRequestBytes = 5 << 20
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	// 合法 JSON 末尾补空白，超过 SDK 默认 4MiB 但低于配置上限。
	body := `{"jsonrpc":"2.0","id":11,"method":"ping"}` + strings.Repeat(" ", (4<<20)+512)
	resp := doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", testPATRead, body, nil)
	if resp.status != http.StatusOK {
		t.Fatalf("large read request status = %d body=%s", resp.status, resp.text())
	}
	if !strings.Contains(resp.text(), `"id":11`) || !strings.Contains(resp.text(), `"result"`) {
		t.Fatalf("large read request response = %s", resp.text())
	}
}

func TestMCPConfiguredBodyLimitReturnsEnvelope(t *testing.T) {
	const limit = 5 << 20
	env := newProtocolEnv(t, func(opts *Options) {
		opts.MaxRequestBytes = limit
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	body := `{"jsonrpc":"2.0","id":12,"method":"ping","pad":"` + strings.Repeat("x", limit) + `"}`
	resp := doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", testPATRead, body, nil)
	assertMCPErrorEnvelope(t, resp, http.StatusRequestEntityTooLarge, "Request body too large")
}
