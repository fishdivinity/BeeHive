// Package auth 提供认证纯原语：HS256 JWT 的签发与校验、scope 判定、Bearer 解析、
// PAT 生成与校验，以及透明刷新和 2FA challenge 兑换所需的纯函数契约。
//
// 包内不接触数据库、HTTP 与全局配置；时间、随机数与密钥由调用方注入，
// 这样路由层可以把持久化与状态码翻译留在自己边界内，测试也能得到确定结果。
package auth
