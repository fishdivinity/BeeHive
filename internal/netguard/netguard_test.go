package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseAllowlistValidation(t *testing.T) {
	valid := []string{
		"",
		"localhost",
		"localhost:11434",
		"127.0.0.1",
		"127.0.0.1:11434",
		"10.0.0.0/8",
		"::1",
		"[::1]:11434",
		"fd00:1234::/32",
		"api.internal.example:443",
	}
	for _, raw := range valid {
		if _, err := ParseAllowlist(raw); err != nil {
			t.Errorf("ParseAllowlist(%q): %v", raw, err)
		}
	}
	invalid := []string{
		"http://localhost:11434",
		"localhost:0",
		"localhost:70000",
		"*.internal",
		"10.0.0.0/8:443",
		"host/path",
		"bad host",
		"[not-ipv6]",
		"user@host",
	}
	for _, raw := range invalid {
		if _, err := ParseAllowlist(raw); err == nil {
			t.Errorf("ParseAllowlist(%q) succeeded", raw)
		}
	}
}

func TestPolicyPermitsPublicPrivateAndAlwaysDenied(t *testing.T) {
	p, err := ParseAllowlist("127.0.0.1:11434,10.1.0.0/16,internal.local,[::1]:8080")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		host string
		ip   string
		port int
		want bool
	}{
		{"example.com", "8.8.8.8", 443, true},
		{"example.com", "10.0.0.1", 443, false},
		{"127.0.0.1", "127.0.0.1", 11434, true},
		{"127.0.0.1", "127.0.0.1", 11435, false},
		{"example.com", "10.1.2.3", 443, true},
		{"example.com", "10.2.0.1", 443, false},
		{"internal.local", "192.168.1.20", 11434, true},
		{"internal.local", "192.168.1.20", 443, true},
		{"::1", "::1", 8080, true},
		{"::1", "::1", 8081, false},
		{"169.254.169.254", "169.254.169.254", 80, false},
		{"metadata.example", "100.100.100.200", 80, false},
		{"metadata.example", "fd00:ec2::254", 80, false},
		{"example.com", "0.0.0.0", 80, false},
		{"example.com", "::ffff:127.0.0.1", 80, false},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if got := p.permits(c.host, ip, c.port); got != c.want {
			t.Errorf("permits(%s,%s,%d)=%v want %v", c.host, c.ip, c.port, got, c.want)
		}
	}
}

func TestHTTPClientBlocksLoopbackByDefaultAndAllowsExplicitRule(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	blocked := (&Policy{}).HTTPClient(true)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := blocked.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("default policy request error = %v, want ErrBlocked", err)
	}
	if resp != nil {
		t.Fatalf("default policy request returned response %+v", resp)
	}

	allowedPolicy, err := ParseAllowlist("127.0.0.1:" + port)
	if err != nil {
		t.Fatal(err)
	}
	req, err = http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = allowedPolicy.HTTPClient(true).Do(req)
	if err != nil {
		t.Fatalf("explicit allowlist request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	wrongPort, err := ParseAllowlist("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongPort.DialContext(context.Background(), "tcp", server.Listener.Addr().String()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("port mismatch error = %v, want ErrBlocked", err)
	}
}

func TestValidateURL(t *testing.T) {
	for _, raw := range []string{"file:///etc/passwd", "ftp://example.com/x", "http://user:pass@example.com/x", "http:///x"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, raw, nil)
		if err != nil {
			continue
		}
		if err := ValidateURL(req.URL); !errors.Is(err, ErrBlocked) {
			t.Errorf("ValidateURL(%q) = %v, want ErrBlocked", raw, err)
		}
	}
}
