package routers

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
)

// spaRejectedPrefixes 是不会被前端回退路由拦截的路径前缀。
//
// 按"去掉前导斜杠后的路径"匹配，与上游一致：因此 /wssomething 这类同前缀
// 路径也会被拒，而不是安静地回一个 index.html。
var spaRejectedPrefixes = []string{"api/", "docs", "redoc", "openapi.json", "healthz", "ws"}

// staticContentTypes 固定常见 Web 资源的类型，不依赖操作系统的 MIME 表。
//
// Windows 上 mime.TypeByExtension 会优先用注册表里的扩展名映射：实测 .svg 得到
// image/svg（Chrome 不渲染 logo）、.webmanifest 得到 application/octet-stream
// （PWA manifest 被拒）。显式表覆盖这些差异；未列出的扩展名仍回落到标准库。
var staticContentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".htm":         "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".cjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".json":        "application/json",
	".map":         "application/json",
	".svg":         "image/svg+xml",
	".webmanifest": "application/manifest+json",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".avif":        "image/avif",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".otf":         "font/otf",
	".wasm":        "application/wasm",
	".txt":         "text/plain; charset=utf-8",
}

// staticContentType 按扩展名（不区分大小写）返回静态资源的 Content-Type。
func staticContentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if contentType, ok := staticContentTypes[ext]; ok {
		return contentType
	}
	if contentType := mime.TypeByExtension(ext); contentType != "" {
		return contentType
	}
	return "application/octet-stream"
}

// newSPAHandler 返回静态托管处理器：命中真实文件就回文件，否则回首页。
//
// 用 os.Root 限定访问范围，请求路径无法越出静态目录。
func newSPAHandler(staticDir string) (fiber.Handler, error) {
	root, err := os.OpenRoot(staticDir)
	if err != nil {
		return nil, fmt.Errorf("打开静态目录 %s：%w", staticDir, err)
	}
	handler, err := newSPAHandlerForRoot(root, staticDir)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return handler, nil
}

// newSPAHandlerForRoot 用调用方打开的目录构造处理器，便于测试在结束时关闭句柄。
func newSPAHandlerForRoot(root *os.Root, staticDir string) (fiber.Handler, error) {
	indexBody, err := os.ReadFile(filepath.Join(staticDir, "index.html"))
	if err != nil {
		return nil, fmt.Errorf("静态目录缺少 index.html：%w", err)
	}
	return func(c fiber.Ctx) error {
		trimmed := strings.TrimPrefix(c.Path(), "/")
		for _, prefix := range spaRejectedPrefixes {
			if strings.HasPrefix(trimmed, prefix) {
				return httpx.NewError(http.StatusNotFound, "Not Found")
			}
		}
		if trimmed != "" && !strings.HasSuffix(trimmed, "/") {
			if file, openErr := root.Open(trimmed); openErr == nil {
				if info, statErr := file.Stat(); statErr == nil && !info.IsDir() {
					return sendFile(c, file, trimmed)
				}
				_ = file.Close()
			}
		}
		c.Set(fiber.HeaderContentType, "text/html; charset=utf-8")
		return c.Send(indexBody)
	}, nil
}

// sendFile 把一个已打开的静态文件写进响应。
//
// 先整体读出再发：fasthttp 在响应真正写出时才读 body 流，那时文件已经关闭，
// 直接挂流会得到空响应。静态资源体积有限，换内存换正确性。
func sendFile(c fiber.Ctx, file io.Reader, name string) error {
	body, readErr := io.ReadAll(file)
	if closer, ok := file.(io.Closer); ok {
		_ = closer.Close()
	}
	if readErr != nil {
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
	c.Set(fiber.HeaderContentType, staticContentType(name))
	return c.Send(body)
}
