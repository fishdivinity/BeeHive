package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestAssignRejectsUnsupportedKind(t *testing.T) {
	var target complex128
	err := assign(reflect.ValueOf(&target).Elem(), "1+2i")
	if err == nil || !strings.Contains(err.Error(), "不支持的类型 complex128") {
		t.Fatalf("assign(complex128) error = %v, want 不支持的类型 complex128", err)
	}
}

func TestValidateRejectsForbiddenExchangeRateUpstream(t *testing.T) {
	for _, appEnv := range []string{"development", "production"} {
		cfg := &Config{
			AppEnv:               appEnv,
			JWTSecret:            strings.Repeat("x", 40),
			ExchangeRateUpstream: "https://open.er-api.com/v6/latest",
		}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s 环境应拒绝 open.er-api.com", appEnv)
		}
		cfg.ExchangeRateUpstream = "HTTPS://OPEN.ER-API.COM/v6/latest"
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s 环境应拒绝大小写变体的 open.er-api.com", appEnv)
		}
		cfg.ExchangeRateUpstream = "https://rates.example/v1"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s 环境合法自定义上游被拒：%v", appEnv, err)
		}
	}
}

func TestLoadMCPRecurringEnabledDefaultTrue(t *testing.T) {
	dir := t.TempDir()
	const key = "MCP_RECURRING_ENABLED"
	// 隔离宿主环境里可能已有的同名设置，保证先验证默认值。
	old, had := os.LookupEnv(key)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s：%v", key, err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load 默认：%v", err)
	}
	if !cfg.MCPRecurringEnabled {
		t.Fatal("MCP_RECURRING_ENABLED 默认应启用（true）")
	}
	if got := Defaults()[key]; got != "true" {
		t.Fatalf("Defaults[%s] = %q want true", key, got)
	}
	t.Setenv(key, "false")
	cfg, err = Load(dir)
	if err != nil {
		t.Fatalf("Load false：%v", err)
	}
	if cfg.MCPRecurringEnabled {
		t.Fatal("MCP_RECURRING_ENABLED=false 应关闭")
	}
	t.Setenv(key, "not-a-bool")
	if _, err := Load(dir); err == nil {
		t.Fatal("非法布尔值应报错")
	}
}

func TestLoadExchangeRateCacheTTLHours(t *testing.T) {
	dir := t.TempDir()
	const key = "EXCHANGE_RATE_CACHE_TTL_HOURS"
	old, had := os.LookupEnv(key)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s：%v", key, err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load 未设置：%v", err)
	}
	if cfg.ExchangeRateCacheTTLHours != 12 {
		t.Fatalf("未设置 TTL = %d want 12", cfg.ExchangeRateCacheTTLHours)
	}
	t.Setenv(key, "0")
	cfg, err = Load(dir)
	if err != nil {
		t.Fatalf("Load 显式 0：%v", err)
	}
	if cfg.ExchangeRateCacheTTLHours != 0 {
		t.Fatalf("显式 0 TTL = %d", cfg.ExchangeRateCacheTTLHours)
	}
	t.Setenv(key, "-1")
	cfg, err = Load(dir)
	if err != nil {
		t.Fatalf("Load 显式 -1：%v", err)
	}
	if cfg.ExchangeRateCacheTTLHours != -1 {
		t.Fatalf("显式 -1 TTL = %d", cfg.ExchangeRateCacheTTLHours)
	}
}

func TestLoadInviteRateLimitDefaultsAndOverride(t *testing.T) {
	keys := []string{
		"INVITE_RATE_LIMIT_WINDOW_SECONDS",
		"INVITE_RATE_LIMIT_MAX_REQUESTS",
		"INVITE_IP_RATE_LIMIT_MAX_REQUESTS",
		"INVITE_LOCKOUT_WINDOW_SECONDS",
		"INVITE_LOCKOUT_MAX_FAILURES",
		"INVITE_IP_LOCKOUT_MAX_FAILURES",
		"INVITE_LOCKOUT_DURATION_SECONDS",
	}
	type saved struct {
		value string
		had   bool
	}
	old := make(map[string]saved, len(keys))
	t.Cleanup(func() {
		for _, key := range keys {
			if prev := old[key]; prev.had {
				_ = os.Setenv(key, prev.value)
			} else {
				_ = os.Unsetenv(key)
			}
		}
	})
	for _, key := range keys {
		value, had := os.LookupEnv(key)
		old[key] = saved{value: value, had: had}
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s：%v", key, err)
		}
	}
	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.InviteRateLimitWindowSeconds != 60 || cfg.InviteRateLimitMaxRequests != 10 ||
		cfg.InviteIPRateLimitMaxRequests != 30 || cfg.InviteLockoutWindowSeconds != 900 ||
		cfg.InviteLockoutMaxFailures != 10 || cfg.InviteIPLockoutMaxFailures != 30 ||
		cfg.InviteLockoutDurationSeconds != 900 {
		t.Fatalf("invite rate limit defaults mismatch: %+v", cfg)
	}
	t.Setenv("INVITE_RATE_LIMIT_MAX_REQUESTS", "7")
	cfg, err = Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load override: %v", err)
	}
	if cfg.InviteRateLimitMaxRequests != 7 {
		t.Fatalf("InviteRateLimitMaxRequests = %d want 7", cfg.InviteRateLimitMaxRequests)
	}
}
