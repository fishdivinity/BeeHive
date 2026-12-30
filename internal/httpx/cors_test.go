package httpx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestWriteErrorSetsHeadersAndCORSExposesRetryAfter(t *testing.T) {
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	app.Use(CORS(CORSConfig{AllowedOrigins: []string{"https://web.example"}}))
	app.Post("/limited", func(c fiber.Ctx) error {
		return NewError(http.StatusTooManyRequests, "Too many invite requests. Please try again later.").
			WithHeader("Retry-After", "37")
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/limited", nil)
	req.Header.Set("Origin", "https://web.example")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d body=%s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("Retry-After"); got != "37" {
		t.Fatalf("Retry-After = %q want 37", got)
	}
	if got := resp.Header.Get(HeaderExposeHeaders); got != "Retry-After" {
		t.Fatalf("Access-Control-Expose-Headers = %q want Retry-After", got)
	}
	if got := resp.Header.Get(HeaderAllowOrigin); got != "https://web.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v raw=%s", err, raw)
	}
	errObj, _ := body["error"].(map[string]any)
	if got := errObj["code"]; got != "RATE_LIMITED" {
		t.Fatalf("error.code = %v want RATE_LIMITED body=%s", got, raw)
	}
	if got := body["detail"]; got != "Too many invite requests. Please try again later." {
		t.Fatalf("detail = %v", got)
	}
}

func TestCORSExposesRetryAfterOnlyForAllowedOrigin(t *testing.T) {
	app := fiber.New()
	app.Use(CORS(CORSConfig{AllowedOrigins: []string{"https://web.example"}}))
	app.Get("/ping", func(c fiber.Ctx) error { return c.SendString("pong") })

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got := resp.Header.Get(HeaderExposeHeaders); got != "" {
		t.Fatalf("disallowed origin got Expose-Headers %q", got)
	}
	if got := resp.Header.Get(HeaderAllowOrigin); got != "" {
		t.Fatalf("disallowed origin got Allow-Origin %q", got)
	}
}
