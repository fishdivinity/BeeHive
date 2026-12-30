package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestAccessLogRecordsFinalStatus(t *testing.T) {
	var buf bytes.Buffer
	accessLogger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := NewMetrics()
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	Install(app, Deps{Logger: quiet, ErrorLogger: quiet, AccessLogger: accessLogger, Metrics: metrics})
	app.Get("/notfound", func(c fiber.Ctx) error {
		return NewError(http.StatusNotFound, "Not Found")
	})
	app.Get("/unprocessable", func(c fiber.Ctx) error {
		return ValidationError([]any{map[string]any{"loc": []any{"body", "email"}, "msg": "Field required", "type": "value_error"}})
	})
	app.Get("/boom", func(c fiber.Ctx) error { return errors.New("boom") })
	app.Get("/panic", func(c fiber.Ctx) error { panic("boom") })
	app.Get("/ok", func(c fiber.Ctx) error { return JSON(c, http.StatusOK, map[string]any{"ok": true}) })

	cases := []struct {
		path       string
		wantStatus int
	}{
		{"/notfound", http.StatusNotFound},
		{"/unprocessable", http.StatusUnprocessableEntity},
		{"/boom", http.StatusInternalServerError},
		{"/panic", http.StatusInternalServerError},
		{"/ok", http.StatusOK},
	}
	for _, tc := range cases {
		buf.Reset()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.path, nil)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("%s response status = %d, want %d", tc.path, resp.StatusCode, tc.wantStatus)
		}
		line := strings.TrimSpace(buf.String())
		if line == "" {
			t.Fatalf("%s: no access log written", tc.path)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("%s: access log not JSON: %q", tc.path, line)
		}
		if int(entry["status"].(float64)) != tc.wantStatus {
			t.Fatalf("%s: access log status = %v, want %d (line=%s)", tc.path, entry["status"], tc.wantStatus, line)
		}
	}
}
