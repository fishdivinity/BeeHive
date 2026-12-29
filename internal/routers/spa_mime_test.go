package routers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
)

const spaTestIndex = "<!doctype html><html><body><div id=\"root\"></div></body></html>"

type spaMIMECase struct {
	path        string
	contentType string
	body        string
}

// spaMIMEStaticCases 覆盖全部显式映射与 web/dist 里实际存在的扩展名。
var spaMIMEStaticCases = []spaMIMECase{
	{"/index.html", "text/html; charset=utf-8", spaTestIndex},
	{"/legacy.htm", "text/html; charset=utf-8", "<html>legacy</html>"},
	{"/assets/index-abc.js", "text/javascript; charset=utf-8", "export const answer = 42;"},
	{"/sw.js", "text/javascript; charset=utf-8", "self.addEventListener('install', () => {});"},
	{"/module.mjs", "text/javascript; charset=utf-8", "export default 1;"},
	{"/legacy.cjs", "text/javascript; charset=utf-8", "module.exports = 1;"},
	{"/assets/index.css", "text/css; charset=utf-8", "body { margin: 0; }"},
	{"/data.json", "application/json", `{"ok":true}`},
	{"/assets/index.js.map", "application/json", `{"version":3}`},
	{"/branding/logo.svg", "image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`},
	{"/manifest.webmanifest", "application/manifest+json", `{"name":"BeeHive"}`},
	{"/branding/favicon-216.png", "image/png", "png-bytes"},
	{"/img/photo.jpg", "image/jpeg", "jpg-bytes"},
	{"/img/photo.jpeg", "image/jpeg", "jpeg-bytes"},
	{"/img/animation.gif", "image/gif", "gif-bytes"},
	{"/img/photo.webp", "image/webp", "webp-bytes"},
	{"/img/photo.avif", "image/avif", "avif-bytes"},
	{"/favicon.ico", "image/x-icon", "ico-bytes"},
	{"/fonts/icons.woff", "font/woff", "woff-bytes"},
	{"/fonts/icons.woff2", "font/woff2", "woff2-bytes"},
	{"/fonts/text.ttf", "font/ttf", "ttf-bytes"},
	{"/fonts/text.otf", "font/otf", "otf-bytes"},
	{"/app.wasm", "application/wasm", "wasm-bytes"},
	{"/robots.txt", "text/plain; charset=utf-8", "User-agent: *\n"},
	{"/mystery.beehive-unknown", "application/octet-stream", "unknown-bytes"},
}

func writeSPAFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("创建目录 %s：%v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("写入 %s：%v", full, err)
		}
	}
	return dir
}

func newSPATestApp(t *testing.T, files map[string]string) *fiber.App {
	t.Helper()
	dir := writeSPAFiles(t, files)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("打开静态目录：%v", err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("关闭静态目录：%v", err)
		}
	})
	handler, err := newSPAHandlerForRoot(root, dir)
	if err != nil {
		t.Fatalf("构造 SPA 处理器：%v", err)
	}
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
	app.Get("/*", handler)
	return app
}

func spaTestGet(t *testing.T, app *fiber.App, target string) (int, http.Header, string) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil), defaultAppTestConfig)
	if err != nil {
		t.Fatalf("请求 %s：%v", target, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("关闭 %s 响应体：%v", target, err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取 %s 响应体：%v", target, err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

// TestSPAStaticMIME 锁住静态资源 Content-Type 不随操作系统 MIME 表变化。
//
// Windows 注册表会把 .svg 报成 image/svg、.webmanifest 报成
// application/octet-stream，这里对两个实测故障点和其余常见 Web 类型逐一断言。
func TestSPAStaticMIME(t *testing.T) {
	files := map[string]string{"index.html": spaTestIndex}
	for _, tc := range spaMIMEStaticCases {
		files[strings.TrimPrefix(tc.path, "/")] = tc.body
	}
	app := newSPATestApp(t, files)

	for _, tc := range spaMIMEStaticCases {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			status, header, body := spaTestGet(t, app, tc.path)
			if status != http.StatusOK {
				t.Fatalf("GET %s 状态码 = %d，期望 200", tc.path, status)
			}
			if got := header.Get("Content-Type"); got != tc.contentType {
				t.Fatalf("GET %s Content-Type = %q，期望 %q", tc.path, got, tc.contentType)
			}
			if body != tc.body {
				t.Fatalf("GET %s 响应体 = %q，期望 %q", tc.path, body, tc.body)
			}
		})
	}
}

// TestSPAStaticRoutingAndFallback 锁住文件命中、SPA 回退与拒绝前缀的既有语义。
func TestSPAStaticRoutingAndFallback(t *testing.T) {
	app := newSPATestApp(t, map[string]string{
		"index.html":           spaTestIndex,
		"assets/app.js":        "console.log('app');",
		"assets/app.css":       "body{}",
		"branding/logo.svg":    `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"manifest.webmanifest": `{"name":"BeeHive"}`,
		"branding/favicon.png": "png-bytes",
	})

	// 根路径与前端路由返回 index.html。
	for _, target := range []string{"/", "/login", "/app/overview", "/some/deep/unknown/route"} {
		status, header, body := spaTestGet(t, app, target)
		if status != http.StatusOK || body != spaTestIndex {
			t.Fatalf("GET %s = %d %q，期望 200 与 index.html", target, status, body)
		}
		if got := header.Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Fatalf("GET %s Content-Type = %q，期望 text/html; charset=utf-8", target, got)
		}
	}

	// 缺失文件、目录路径与带查询串的资源仍按原语义处理。
	for _, target := range []string{"/assets/missing.js", "/assets", "/assets/"} {
		status, header, body := spaTestGet(t, app, target)
		if status != http.StatusOK || body != spaTestIndex {
			t.Fatalf("GET %s = %d %q，期望回退 index.html", target, status, body)
		}
		if got := header.Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Fatalf("GET %s Content-Type = %q，期望 text/html; charset=utf-8", target, got)
		}
	}

	status, header, body := spaTestGet(t, app, "/assets/app.js?v=1")
	if status != http.StatusOK || body != "console.log('app');" {
		t.Fatalf("GET /assets/app.js?v=1 = %d %q", status, body)
	}
	if got := header.Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("GET /assets/app.js?v=1 Content-Type = %q", got)
	}

	// /api/ 前缀不能被 SPA 回退路由拦截。
	for _, target := range []string{"/api/v1/missing", "/docs", "/redoc", "/openapi.json", "/healthz", "/ws"} {
		status, _, body := spaTestGet(t, app, target)
		if status != http.StatusNotFound {
			t.Fatalf("GET %s 状态码 = %d，期望 404", target, status)
		}
		if strings.Contains(body, "id=\"root\"") {
			t.Fatalf("GET %s 不应回退到 index.html：%q", target, body)
		}
		if !strings.Contains(body, "NOT_FOUND") {
			t.Fatalf("GET %s 响应缺少 NOT_FOUND 信封：%q", target, body)
		}
	}
}

// TestSPAStaticHandlerRequiresIndex 锁住启动期检查：没有 index.html 时不注册回退路由。
func TestSPAStaticHandlerRequiresIndex(t *testing.T) {
	if _, err := newSPAHandler(writeSPAFiles(t, map[string]string{"assets/app.js": "1;"})); err == nil {
		t.Fatal("缺少 index.html 时 newSPAHandler 应返回错误")
	}
	if _, err := newSPAHandler(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("静态目录不存在时 newSPAHandler 应返回错误")
	}
}

// TestStaticContentTypeMapping 校验扩展名大小写与未知类型的默认处理。
func TestStaticContentTypeMapping(t *testing.T) {
	cases := map[string]string{
		"LOGO.SVG":                "image/svg+xml",
		"Manifest.WEBMANIFEST":    "application/manifest+json",
		"assets/INDEX.JS":         "text/javascript; charset=utf-8",
		"fonts/icons.WOFF2":       "font/woff2",
		"archive.beehive-unknown": "application/octet-stream",
		"no-extension":            "application/octet-stream",
	}
	for name, want := range cases {
		if got := staticContentType(name); got != want {
			t.Fatalf("staticContentType(%q) = %q，期望 %q", name, got, want)
		}
	}
}
