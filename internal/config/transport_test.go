package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/contract"
)

var transportEnvKeys = []string{
	"HTTP_READ_TIMEOUT", "HTTP_WRITE_TIMEOUT", "HTTP_IDLE_TIMEOUT",
	"HTTP_UPLOAD_READ_TIMEOUT", "HTTP_STREAM_WRITE_TIMEOUT", "WS_IDLE_TIMEOUT",
	"HTTP_MAX_HEADER_BYTES", "HTTP_MAX_HEADER_COUNT",
	"HTTP_DEFAULT_BODY_LIMIT_BYTES", "HTTP_AUTH_BODY_LIMIT_BYTES",
	"WS_MAX_CONNECTIONS", "WS_MAX_CONNECTIONS_PER_USER",
	"WS_SEND_QUEUE_SIZE", "WS_SEND_QUEUE_BYTES",
}

func unsetTransportEnv(t *testing.T) {
	t.Helper()
	for _, key := range transportEnvKeys {
		old, had := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
}

func TestConfigFieldsMatchContract(t *testing.T) {
	typ := reflect.TypeOf(Config{})
	byEnv := map[string]string{}
	for i := range typ.NumField() {
		field := typ.Field(i)
		env := field.Tag.Get("env")
		if env == "" {
			continue
		}
		byEnv[env] = field.Name
	}
	for _, key := range contract.ConfigKeys {
		if _, ok := byEnv[key.Env]; !ok {
			t.Errorf("contract key %s (%s) has no Config field with env tag", key.Env, key.Field)
			continue
		}
		delete(byEnv, key.Env)
	}
	for env, field := range byEnv {
		t.Errorf("Config field %s (env %s) is missing from contract.ConfigKeys", field, env)
	}
}

func TestLoadTransportDefaultsAndDotEnv(t *testing.T) {
	unsetTransportEnv(t)
	// Defaults come from the contract table.
	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.HTTPReadTimeout != "60s" || cfg.HTTPWriteTimeout != "120s" || cfg.HTTPIdleTimeout != "60s" ||
		cfg.HTTPUploadReadTimeout != "600s" || cfg.HTTPStreamWriteTimeout != "1800s" || cfg.WSIdleTimeout != "90s" {
		t.Fatalf("transport duration defaults = %q %q %q %q %q %q",
			cfg.HTTPReadTimeout, cfg.HTTPWriteTimeout, cfg.HTTPIdleTimeout,
			cfg.HTTPUploadReadTimeout, cfg.HTTPStreamWriteTimeout, cfg.WSIdleTimeout)
	}
	if cfg.HTTPMaxHeaderBytes != 16384 || cfg.HTTPMaxHeaderCount != 100 ||
		cfg.HTTPDefaultBodyLimitBytes != 1048576 || cfg.HTTPAuthBodyLimitBytes != 65536 ||
		cfg.WSMaxConnections != 4096 || cfg.WSMaxConnectionsPerUser != 16 ||
		cfg.WSSendQueueSize != 64 || cfg.WSSendQueueBytes != 1048576 {
		t.Fatalf("transport numeric defaults mismatch: %+v", cfg)
	}
	for _, key := range transportEnvKeys {
		if _, ok := Defaults()[key]; !ok {
			t.Fatalf("Defaults() missing %s", key)
		}
	}

	dir := t.TempDir()
	envFile := strings.Join([]string{
		"HTTP_READ_TIMEOUT=7s",
		"HTTP_WRITE_TIMEOUT=8",
		"HTTP_IDLE_TIMEOUT=9s",
		"HTTP_UPLOAD_READ_TIMEOUT=10s",
		"HTTP_STREAM_WRITE_TIMEOUT=11s",
		"WS_IDLE_TIMEOUT=45s",
		"HTTP_MAX_HEADER_BYTES=2048",
		"HTTP_MAX_HEADER_COUNT=60",
		"HTTP_DEFAULT_BODY_LIMIT_BYTES=4096",
		"HTTP_AUTH_BODY_LIMIT_BYTES=1024",
		"WS_MAX_CONNECTIONS=12",
		"WS_MAX_CONNECTIONS_PER_USER=3",
		"WS_SEND_QUEUE_SIZE=8",
		"WS_SEND_QUEUE_BYTES=8192",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envFile), 0o600); err != nil {
		t.Fatal(err)
	}
	fromDotEnv, err := Load(dir)
	if err != nil {
		t.Fatalf("Load .env: %v", err)
	}
	if fromDotEnv.HTTPReadTimeout != "7s" || fromDotEnv.HTTPWriteTimeout != "8" ||
		fromDotEnv.HTTPIdleTimeout != "9s" || fromDotEnv.HTTPUploadReadTimeout != "10s" ||
		fromDotEnv.HTTPStreamWriteTimeout != "11s" || fromDotEnv.WSIdleTimeout != "45s" ||
		fromDotEnv.HTTPMaxHeaderBytes != 2048 || fromDotEnv.HTTPMaxHeaderCount != 60 ||
		fromDotEnv.HTTPDefaultBodyLimitBytes != 4096 || fromDotEnv.HTTPAuthBodyLimitBytes != 1024 ||
		fromDotEnv.WSMaxConnections != 12 || fromDotEnv.WSMaxConnectionsPerUser != 3 ||
		fromDotEnv.WSSendQueueSize != 8 || fromDotEnv.WSSendQueueBytes != 8192 {
		t.Fatalf(".env transport values not loaded: %+v", fromDotEnv)
	}
	// Process environment overrides the file.
	t.Setenv("HTTP_READ_TIMEOUT", "13s")
	fromEnv, err := Load(dir)
	if err != nil {
		t.Fatalf("Load env override: %v", err)
	}
	if fromEnv.HTTPReadTimeout != "13s" {
		t.Fatalf("HTTP_READ_TIMEOUT = %q, want 13s", fromEnv.HTTPReadTimeout)
	}
}

func TestValidateTransportValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"read non-duration", Config{HTTPReadTimeout: "abc"}},
		{"read zero duration", Config{HTTPReadTimeout: "0s"}},
		{"read negative duration", Config{HTTPReadTimeout: "-1s"}},
		{"write bare zero", Config{HTTPWriteTimeout: "0"}},
		{"idle fractional bare", Config{HTTPIdleTimeout: "1.5"}},
		{"upload negative", Config{HTTPUploadReadTimeout: "-5"}},
		{"stream invalid", Config{HTTPStreamWriteTimeout: "soon"}},
		{"ws idle zero", Config{WSIdleTimeout: "0s"}},
		{"max header negative", Config{HTTPMaxHeaderBytes: -1}},
		{"max header count negative", Config{HTTPMaxHeaderCount: -2}},
		{"default body negative", Config{HTTPDefaultBodyLimitBytes: -1}},
		{"auth body negative", Config{HTTPAuthBodyLimitBytes: -1}},
		{"ws connections negative", Config{WSMaxConnections: -1}},
		{"ws per user negative", Config{WSMaxConnectionsPerUser: -1}},
		{"ws queue size negative", Config{WSSendQueueSize: -1}},
		{"ws queue bytes negative", Config{WSSendQueueBytes: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.AppEnv = "development"
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate accepted invalid transport config: %+v", tc.cfg)
			}
		})
	}
	valid := Config{
		AppEnv:                    "development",
		HTTPReadTimeout:           "7s",
		HTTPWriteTimeout:          "8",
		HTTPIdleTimeout:           "150ms",
		HTTPUploadReadTimeout:     "10s",
		HTTPStreamWriteTimeout:    "1m",
		WSIdleTimeout:             "45s",
		HTTPMaxHeaderBytes:        2048,
		HTTPMaxHeaderCount:        60,
		HTTPDefaultBodyLimitBytes: 4096,
		HTTPAuthBodyLimitBytes:    1024,
		WSMaxConnections:          12,
		WSMaxConnectionsPerUser:   3,
		WSSendQueueSize:           8,
		WSSendQueueBytes:          8192,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate rejected valid transport config: %v", err)
	}
	// Zero/empty values mean "unset" and remain valid.
	if err := (&Config{AppEnv: "development"}).Validate(); err != nil {
		t.Fatalf("Validate rejected zero transport config: %v", err)
	}
}

func TestParsePositiveDuration(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"7s":    7 * time.Second,
		"7":     7 * time.Second,
		"1m30s": 90 * time.Second,
		"150ms": 150 * time.Millisecond,
	} {
		got, err := ParsePositiveDuration(raw)
		if err != nil || got != want {
			t.Errorf("ParsePositiveDuration(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "0", "0s", "-1", "-1s", "abc", "1.5", "1h30"} {
		if _, err := ParsePositiveDuration(raw); err == nil {
			t.Errorf("ParsePositiveDuration(%q) succeeded, want error", raw)
		}
	}
}
