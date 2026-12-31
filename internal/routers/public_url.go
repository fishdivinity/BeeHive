package routers

import (
	"strings"

	"github.com/gofiber/fiber/v3"
)

// publicOrigin 还原本次请求对外的来源（scheme://host）。
//
// 优先取反向代理提供的 X-Forwarded-*：容器内服务只监听 http，
// 用请求自身会拼出 http://127.0.0.1:8080 这种客户端拿不到的地址。
// 端口要进 URL，所以取 Host 而不是 Hostname——后者会把端口丢掉。
// 转发头只应在可信反向代理后使用；代理必须覆盖客户端自带的同名头，
// 服务也不能绕过代理直接暴露给不可信网络。
func publicOrigin(c fiber.Ctx) string {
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

// firstForwarded 取转发链里的第一个值：多级代理会串成逗号分隔列表。
func firstForwarded(value string) string {
	if value == "" {
		return ""
	}
	first, _, _ := strings.Cut(value, ",")
	return strings.TrimSpace(first)
}

// inviteShareURL 生成邀请分享地址。
//
// 显式配置 INVITE_SHARE_ORIGIN 时以它为固定公开来源，供直连或希望固定主域名的场景；
// 未配置时按本次请求的公开地址生成，域名由反向代理的入口或实际访问地址决定，
// 应用不再重复维护域名。
func inviteShareURL(c fiber.Ctx, configuredOrigin, code string) string {
	origin := strings.TrimSpace(configuredOrigin)
	if origin == "" {
		origin = publicOrigin(c)
	}
	return strings.TrimRight(origin, "/") + "/invite/" + code
}
