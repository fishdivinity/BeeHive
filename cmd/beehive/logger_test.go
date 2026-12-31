package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/loggingring"
)

func TestNewBaseLoggerUsesLevelForStdoutAndRing(t *testing.T) {
	var out bytes.Buffer
	ring := loggingring.New(100)
	level := new(slog.LevelVar)
	logger := newBaseLogger(&out, ring, level)

	logger.Info("info entry")
	logger.Debug("debug entry")
	if !strings.Contains(out.String(), "info entry") {
		t.Fatalf("stdout 缺少 INFO 日志：%q", out.String())
	}
	if strings.Contains(out.String(), "debug entry") {
		t.Fatalf("默认 info 阈值下 stdout 出现 DEBUG：%q", out.String())
	}
	if entries := ring.Snapshot(loggingring.Query{Limit: 100}); len(entries) != 1 || entries[0].Message != "info entry" {
		t.Fatalf("ring 条目 = %+v，期望只有 INFO", entries)
	}

	level.Set(slog.LevelDebug)
	out.Reset()
	logger.Debug("debug now")
	if !strings.Contains(out.String(), "debug now") {
		t.Fatalf("LOG_LEVEL=debug 时 stdout 缺少 DEBUG：%q", out.String())
	}
	if entries := ring.Snapshot(loggingring.Query{Limit: 100}); len(entries) != 2 || entries[1].Message != "debug now" {
		t.Fatalf("ring 条目 = %+v，期望包含 DEBUG", entries)
	}
}
