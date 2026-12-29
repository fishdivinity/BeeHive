package routers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
)

func TestBuildUsesConfigTransportOverrides(t *testing.T) {
	t.Setenv("HTTP_READ_TIMEOUT", "7s")
	t.Setenv("HTTP_WRITE_TIMEOUT", "9s")
	t.Setenv("HTTP_IDLE_TIMEOUT", "11s")
	t.Setenv("HTTP_MAX_HEADER_BYTES", "8192")
	t.Setenv("HTTP_MAX_HEADER_COUNT", "60")
	t.Setenv("HTTP_UPLOAD_READ_TIMEOUT", "600s")
	t.Setenv("HTTP_STREAM_WRITE_TIMEOUT", "1800s")
	t.Setenv("HTTP_DEFAULT_BODY_LIMIT_BYTES", "3145728")
	t.Setenv("HTTP_AUTH_BODY_LIMIT_BYTES", "131072")

	// Empty Config fields fall back to the HTTP_* environment.
	fallback := transportConfigFor(&config.Config{})
	if fallback.DefaultBodyLimit != 3145728 || fallback.AuthBodyLimit != 131072 {
		t.Fatalf("env body limit fallback = %d/%d", fallback.DefaultBodyLimit, fallback.AuthBodyLimit)
	}

	env := newWriteTestEnv(t, func(cfg *config.Config) {
		cfg.HTTPReadTimeout = "13s"
		cfg.HTTPWriteTimeout = "17s"
		cfg.HTTPIdleTimeout = "19s"
		cfg.HTTPUploadReadTimeout = "25s"
		cfg.HTTPStreamWriteTimeout = "35s"
		cfg.HTTPMaxHeaderBytes = 4096
		cfg.HTTPMaxHeaderCount = 55
		cfg.HTTPDefaultBodyLimitBytes = 2 << 20
		cfg.HTTPAuthBodyLimitBytes = 32 << 10
	})
	appCfg := env.app.Config()
	if appCfg.ReadTimeout != 13*time.Second || appCfg.WriteTimeout != 17*time.Second || appCfg.IdleTimeout != 19*time.Second {
		t.Fatalf("fiber timeouts = read %v write %v idle %v", appCfg.ReadTimeout, appCfg.WriteTimeout, appCfg.IdleTimeout)
	}
	if appCfg.ReadBufferSize != 4096 {
		t.Fatalf("fiber ReadBufferSize = %d, want 4096 from Config", appCfg.ReadBufferSize)
	}
	if got := bodyLimit(env.cfg); got != appCfg.BodyLimit {
		t.Fatalf("bodyLimit(cfg) = %d, app BodyLimit = %d", got, appCfg.BodyLimit)
	}
	transport := transportConfigFor(env.cfg)
	if transport.UploadReadTimeout != 25*time.Second || transport.StreamWriteTimeout != 35*time.Second {
		t.Fatalf("upload/stream timeouts = %v/%v", transport.UploadReadTimeout, transport.StreamWriteTimeout)
	}
	policy := routeLimitPolicy(env.cfg, transport)
	push := policy.Resolve(http.MethodPost, "/api/v1/sync/push")
	if push.BodyBytes != httpx.LegacyApp40PushBodyLimit {
		t.Fatalf("sync push body limit = %d, want legacy shim %d", push.BodyBytes, httpx.LegacyApp40PushBodyLimit)
	}
	if push.ReadTimeout != 25*time.Second {
		t.Fatalf("sync push read timeout = %v, want upload timeout 25s", push.ReadTimeout)
	}
	if got := policy.Resolve(http.MethodGet, "/api/v1/sync/full").BodyBytes; got != 2<<20 {
		t.Fatalf("other sync route body limit = %d, want %d", got, 2<<20)
	}
	if got := policy.Resolve(http.MethodPost, "/api/v1/profile/me").BodyBytes; got != 2<<20 {
		t.Fatalf("default body limit = %d, want %d", got, 2<<20)
	}
	if got := policy.Resolve(http.MethodPost, "/api/v1/auth/login").BodyBytes; got != 32<<10 {
		t.Fatalf("auth body limit = %d, want %d", got, 32<<10)
	}
	if got := policy.Resolve(http.MethodPost, "/api/v1/attachments/upload").ReadTimeout; got != 25*time.Second {
		t.Fatalf("upload read timeout = %v, want 25s", got)
	}
	if got := policy.Resolve(http.MethodGet, "/api/v1/attachments/x/thumbnail").WriteTimeout; got != 35*time.Second {
		t.Fatalf("stream write timeout = %v, want 35s", got)
	}

	// Header count from Config (55): 60 custom headers are rejected with 431.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	for i := range 60 {
		req.Header.Set("X-Cfg-Limit-"+strconv.Itoa(i), "1")
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("header count request: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("header count status = %d body=%s, want 431", resp.StatusCode, raw)
	}
}

func TestWSHubLimitsFromConfigAndEnvFallback(t *testing.T) {
	t.Setenv("WS_MAX_CONNECTIONS", "20")
	t.Setenv("WS_MAX_CONNECTIONS_PER_USER", "4")
	t.Setenv("WS_IDLE_TIMEOUT", "30s")
	t.Setenv("WS_SEND_QUEUE_SIZE", "10")
	t.Setenv("WS_SEND_QUEUE_BYTES", "2048")

	envLimits := WSHubLimits{
		MaxConnections: 20, MaxConnectionsPerUser: 4,
		IdleTimeout: 30 * time.Second, SendQueueSize: 10, SendQueueBytes: 2048,
	}
	if got := WSHubLimitsForConfig(&config.Config{}); got != envLimits {
		t.Fatalf("empty Config WS limits = %+v, want env %+v", got, envLimits)
	}
	if got := NewWSHubForConfig(nil, nil).limits; got != envLimits {
		t.Fatalf("nil Config hub limits = %+v, want env %+v", got, envLimits)
	}

	cfg := &config.Config{
		WSMaxConnections:        12,
		WSMaxConnectionsPerUser: 3,
		WSIdleTimeout:           "45s",
		WSSendQueueSize:         8,
		WSSendQueueBytes:        8192,
	}
	want := WSHubLimits{
		MaxConnections: 12, MaxConnectionsPerUser: 3,
		IdleTimeout: 45 * time.Second, SendQueueSize: 8, SendQueueBytes: 8192,
	}
	if got := WSHubLimitsForConfig(cfg); got != want {
		t.Fatalf("Config WS limits = %+v, want %+v", got, want)
	}
	if got := NewWSHubForConfig(nil, cfg).limits; got != want {
		t.Fatalf("Config hub limits = %+v, want %+v", got, want)
	}
}
