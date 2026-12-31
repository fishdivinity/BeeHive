package routers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestInviteShareURLUsesConfiguredOrRequestOrigin(t *testing.T) {
	tests := []struct {
		name       string
		target     string
		host       string
		headers    map[string]string
		configured string
		want       string
	}{
		{
			name:       "显式配置优先于请求与转发头",
			target:     "http://internal.test/check",
			headers:    map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "beehive.fishdivinity.top"},
			configured: " https://share.example.test/ ",
			want:       "https://share.example.test/invite/ABC123",
		},
		{
			name:    "反向代理提供对外协议与域名",
			target:  "http://internal.test/check",
			headers: map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "beehive.fishdivinity.top"},
			want:    "https://beehive.fishdivinity.top/invite/ABC123",
		},
		{
			name:    "多级转发取第一个值",
			target:  "http://internal.test/check",
			headers: map[string]string{"X-Forwarded-Proto": "https, http", "X-Forwarded-Host": "alias.example.test, proxy.internal"},
			want:    "https://alias.example.test/invite/ABC123",
		},
		{
			name:   "没有转发头时使用请求自身的协议与 Host",
			target: "http://beehive.example.test:8080/check",
			want:   "http://beehive.example.test:8080/invite/ABC123",
		},
		{
			name:   "请求 Host 字段包含对外域名",
			target: "http://internal.test/check",
			host:   "beehive.example.test",
			want:   "http://beehive.example.test/invite/ABC123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fiber.New()
			got := ""
			app.Get("/check", func(c fiber.Ctx) error {
				got = inviteShareURL(c, tt.configured, "ABC123")
				return c.SendStatus(fiber.StatusNoContent)
			})

			req := httptest.NewRequest(http.MethodGet, tt.target, nil)
			if tt.host != "" {
				req.Host = tt.host
			}
			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}
			resp, err := app.Test(req, defaultAppTestConfig)
			if err != nil {
				t.Fatalf("请求失败：%v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("关闭响应体：%v", err)
			}
			if got != tt.want {
				t.Fatalf("share_url = %q，期望 %q", got, tt.want)
			}
		})
	}
}
