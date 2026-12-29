package ai

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderBlocksLoopbackUnlessAllowlisted(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	req := &TestProviderRequest{
		Provider: TestProviderProvider{
			APIKey:    "sk-test",
			BaseURL:   server.URL,
			TextModel: "model",
		},
		Capability: "text",
	}

	denied := New(Options{TestTextTimeout: time.Second})
	resp, apiErr := denied.TestProvider(context.Background(), "u1", req)
	if apiErr != nil {
		t.Fatalf("apiErr: %+v", apiErr)
	}
	if resp.Success || resp.ErrorCode == nil || *resp.ErrorCode != "AI_TEST_NETWORK" ||
		resp.ErrorMessage == nil || !strings.Contains(*resp.ErrorMessage, "AI_PRIVATE_NETWORK_ALLOWLIST") {
		t.Fatalf("default policy response = %+v", resp)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked request reached loopback server %d times", hits.Load())
	}

	allowed := New(Options{AIPrivateNetworkAllowlist: "127.0.0.1:" + port, TestTextTimeout: time.Second})
	resp, apiErr = allowed.TestProvider(context.Background(), "u1", req)
	if apiErr != nil || !resp.Success || resp.Preview != "ok" {
		t.Fatalf("allowed policy response = %+v, apiErr=%+v", resp, apiErr)
	}
	if hits.Load() != 1 {
		t.Fatalf("allowed request hits = %d, want 1", hits.Load())
	}
}
