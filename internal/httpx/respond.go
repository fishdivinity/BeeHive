package httpx

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

// 契约要求 JSON 里的时间一律 RFC 3339 且以 +00:00 结尾。
//
// 不用 time.RFC3339：它把 UTC 写成 "Z"，与客户端已经习惯了十年的文本形态不同。
// 微秒按 6 位固定输出，与 Python 的 isoformat 一致；整数秒不带小数点。
const (
	layoutUTCSecond = "2006-01-02T15:04:05+00:00"
	layoutUTCMicro  = "2006-01-02T15:04:05.000000+00:00"
)

// FormatTime 把时间序列化成契约要求的文本。naive 时间按 UTC 解释由调用方保证。
func FormatTime(t time.Time) string {
	utc := t.UTC()
	if utc.Nanosecond() == 0 {
		return utc.Format(layoutUTCSecond)
	}
	return utc.Format(layoutUTCMicro)
}

// JSON 是写成功响应的唯一入口。集中一处是为了让时间格式与空值规则只有一份实现。
func JSON(c fiber.Ctx, status int, body any) error {
	return c.Status(status).JSON(body)
}
