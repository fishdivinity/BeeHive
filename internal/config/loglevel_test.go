package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLogLevel(t *testing.T) {
	for raw, want := range map[string]slog.Level{
		"":        slog.LevelInfo,
		"info":    slog.LevelInfo,
		"INFO":    slog.LevelInfo,
		" debug ": slog.LevelDebug,
		"Warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"ERROR":   slog.LevelError,
		"Error":   slog.LevelError,
	} {
		got, err := ParseLogLevel(raw)
		if err != nil {
			t.Errorf("ParseLogLevel(%q) error = %v", raw, err)
			continue
		}
		if got != want {
			t.Errorf("ParseLogLevel(%q) = %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{"verbose", "trace", "fatal", "0"} {
		if _, err := ParseLogLevel(raw); err == nil {
			t.Errorf("ParseLogLevel(%q) succeeded, want error", raw)
		} else if !strings.Contains(err.Error(), raw) {
			t.Errorf("ParseLogLevel(%q) error = %v, want value in message", raw, err)
		}
	}
}

func TestLoadLogLevelFromContractAndDotEnv(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("LOG_LEVEL default = %q, want info", cfg.LogLevel)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("LOG_LEVEL=debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fromDotEnv, err := Load(dir)
	if err != nil {
		t.Fatalf("Load .env: %v", err)
	}
	if fromDotEnv.LogLevel != "debug" {
		t.Fatalf("LOG_LEVEL from .env = %q, want debug", fromDotEnv.LogLevel)
	}
	t.Setenv("LOG_LEVEL", "error")
	fromEnv, err := Load(dir)
	if err != nil {
		t.Fatalf("Load env: %v", err)
	}
	if fromEnv.LogLevel != "error" {
		t.Fatalf("LOG_LEVEL from process env = %q, want error", fromEnv.LogLevel)
	}
}
