package routers

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
)

// Probes 提供免认证的探针端点。
//
// 它们同时也是部署编排的健康检查与客户端设置页的连通性探针，
// 所以任何鉴权、限流、开关都不作用在它们身上。
type Probes struct {
	Config  *config.Config
	Metrics *httpx.Metrics
	Version Version
	Logger  *slog.Logger
	// VersionPolicy 由 main 注入，缺省时回落到默认版本策略。
	VersionPolicy VersionPolicy
	// Ready 探活数据库；未接存储时保持 nil，探针按未就绪回答。
	Ready func(ctx context.Context) error
}

// readyTimeout 是就绪探针的等待上限。
//
// 比数据库自己的 busy_timeout 短：探针的价值是"尽快给出结论"，
// 等到 5 秒才失败会让编排的判定周期与探针周期重叠。
const readyTimeout = 2 * time.Second

// Version 是构建期注入的版本信息。
type Version struct {
	Name      string
	Version   string
	Commit    string
	BuildTime string
}

// Healthz 是存活探针：只要进程还能回答就返回 ok，不碰任何外部依赖。
func (p Probes) Healthz(c fiber.Ctx) error {
	return httpx.JSON(c, http.StatusOK, map[string]any{"status": "ok"})
}

// ReadyHandler 是就绪探针：数据库答得上才算就绪。
//
// 响应体是裸的 status 而不是错误信封：这是编排与脚本读的探针，不是客户端业务端点，
// 失败只需要 5xx 把流量拿掉；原因进日志，不进响应体。
func (p Probes) ReadyHandler(c fiber.Ctx) error {
	if p.Ready == nil {
		return httpx.JSON(c, http.StatusServiceUnavailable, map[string]any{"status": "not ready"})
	}
	ctx, cancel := context.WithTimeout(c.Context(), readyTimeout)
	defer cancel()
	if err := p.Ready(ctx); err != nil {
		if p.Logger != nil {
			p.Logger.Warn("就绪探针失败", "error", err)
		}
		return httpx.JSON(c, http.StatusServiceUnavailable, map[string]any{"status": "not ready"})
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"status": "ready"})
}

// MetricsText 输出 Prometheus 文本，供采集端抓取。
func (p Probes) MetricsText(c fiber.Ctx) error {
	c.Set(fiber.HeaderContentType, "text/plain; charset=utf-8")
	return c.SendString(p.Metrics.RenderPrometheus())
}

// capabilities 是本实例对外宣称的能力位。
//
// 恒为空数组：能力位是**承诺**——客户端看到某个位就会显示入口并开始调那批端点。
// recurring_rules_v1 更严格，一旦为真会被客户端写进本地偏好永久粘住，服务端事后降级也收不回。
// 所以该键必须存在且为 []，不能省略：省略会让客户端回落到"看 version 是否为空"的隐式判定。
var capabilities = []string{}

// versionPayload 是 /version 的响应体。
//
// name 与 version 是客户端读取的两个字段；commit 与 build_time 只给运维排查用，
// 客户端只取自己认识的键，多出来无副作用。
func (p Probes) versionPayload() map[string]any {
	name := p.Version.Name
	if name == "" {
		name = p.Config.AppName
	}
	policy := p.VersionPolicy.normalized()
	return map[string]any{
		"name":                    name,
		"version":                 policy.CloudVersion,
		"min_app_version":         policy.MinAppVersion,
		"recommended_app_version": policy.RecommendedAppVersion,
		"commit":                  p.Version.Commit,
		"build_time":              p.Version.BuildTime,
		"capabilities":            capabilities,
	}
}

// VersionHandler 输出服务名、版本与能力位。免鉴权，且只读内存。
func (p Probes) VersionHandler(c fiber.Ctx) error {
	return httpx.JSON(c, http.StatusOK, p.versionPayload())
}

// WebConfig 只外露 Web 展示开关，不暴露实例密钥或其它配置。
func (p Probes) WebConfig(c fiber.Ctx) error {
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"project_partnerships_enabled": p.Config.ProjectPartnershipsEnabled,
	})
}

// OAuthProtectedResource 是 MCP 客户端的握手元数据。
//
// 四个字段的形状都是契约：部分 SDK 在 schema 不符时直接抛错而不是降级。
// resource_documentation 指向上游的 MCP 文档——它描述的是协议而不是本实例配置。
func (p Probes) OAuthProtectedResource(c fiber.Ctx) error {
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"resource":                 externalBaseURL(c) + p.Config.APIPrefixOrDefault() + "/mcp",
		"authorization_servers":    []string{},
		"bearer_methods_supported": []string{"header"},
		"resource_documentation":   "https://github.com/TNT-Likely/BeeCount-Cloud/blob/main/docs/MCP.md",
	})
}

// externalBaseURL 还原对外的基址。
//
// 优先取反代给的 X-Forwarded-*：容器里服务自己只监听回环 http，
// 用请求自身会拼出 http://127.0.0.1:8080 这种客户端拿不到的地址。
// 端口要进 URL，所以取 Host 而不是 Hostname——后者会把端口丢掉。
func externalBaseURL(c fiber.Ctx) string {
	scheme := firstForwarded(c.Get("X-Forwarded-Proto"))
	if scheme == "" {
		scheme = strings.ToLower(strings.SplitN(c.Protocol(), "/", 2)[0])
	}
	host := firstForwarded(c.Get("X-Forwarded-Host"))
	if host == "" {
		host = c.Host()
	}
	return scheme + "://" + host
}

// firstForwarded 取转发链里的第一个值：反代会把多级代理串成逗号分隔列表。
func firstForwarded(value string) string {
	if value == "" {
		return ""
	}
	first, _, _ := strings.Cut(value, ",")
	return strings.TrimSpace(first)
}
