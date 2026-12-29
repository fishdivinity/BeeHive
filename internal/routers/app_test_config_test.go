package routers

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

// defaultAppTestConfig 是集成测试请求的默认 app.Test 基线；
// 故意验证超时的用例应显式传入更短的 TestConfig。
var defaultAppTestConfig = fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}
