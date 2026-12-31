package routers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
)

// TestVersionPayloadAdvertisesNothing 锁住"不广告"这条承诺。
//
// 账本间移动与云端周期账单不在本服务实现范围内、也不广告。
// capabilities 一旦出现能力位，就等于承诺，客户端会立刻放出入口并开始调那批端点；
// recurring_rules_v1 还会被客户端写进本地偏好永久粘住。
func TestVersionPayloadAdvertisesNothing(t *testing.T) {
	probes := Probes{
		Config:  &config.Config{AppName: "BeeCount Cloud"},
		Version: Version{Version: "dev", Commit: "abc1234", BuildTime: "2026-11-30T00:00:00+00:00"},
	}
	raw, err := json.Marshal(probes.versionPayload())
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("反序列化失败：%v", err)
	}

	caps, ok := fields["capabilities"]
	if !ok {
		t.Fatal("缺少 capabilities 键：省略该键会让客户端回落到隐式判定")
	}
	if string(caps) != "[]" {
		t.Fatalf("capabilities 必须是空数组，实际 %s", caps)
	}
	if len(capabilities) != 0 {
		t.Fatalf("能力位必须为空，实际 %v", capabilities)
	}

	if string(fields["version"]) == `""` {
		t.Fatal("version 不得为空串：客户端把空版本当成支持周期账单")
	}
	if string(fields["name"]) == `""` {
		t.Fatal("name 不得为空串")
	}
	for _, key := range []string{"commit", "build_time"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("缺少 %s", key)
		}
	}
}

// TestVersionPayloadFallsBackToConfigName 锁住 name 的来源：未注入构建名时用配置里的 app_name。
func TestVersionPayloadFallsBackToConfigName(t *testing.T) {
	probes := Probes{
		Config:  &config.Config{AppName: "BeeCount Cloud"},
		Version: Version{Version: "dev"},
	}
	if got := probes.versionPayload()["name"]; got != "BeeCount Cloud" {
		t.Fatalf("name 应回落到配置，实际 %v", got)
	}
}

func TestWebConfigExposesDomesticOnly(t *testing.T) {
	probes := Probes{Config: &config.Config{
		ProjectPartnershipsEnabled: true,
		AIDomesticOnly:             true,
	}}
	app := fiber.New()
	app.Get("/web-config", probes.WebConfig)
	resp, err := app.Test(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/web-config", nil))
	if err != nil {
		t.Fatalf("请求 web-config：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("解码 web-config：%v", err)
	}
	if body["project_partnerships_enabled"] != true || body["ai_domestic_only"] != true {
		t.Fatalf("web-config = %#v，期望两个开关都为 true", body)
	}
}

// TestReadyReflectsDatabase 锁住就绪探针与数据库的真实关系。
//
// 探针固定返回 200 是最容易犯的错：编排会立刻把流量放进来，而数据库可能还没打开。
// 这里同时验证探针确实装了超时，否则数据库僵死时探针会跟着一起挂住。
func TestReadyReflectsDatabase(t *testing.T) {
	healthy := true
	var sawDeadline bool
	probes := Probes{Ready: func(ctx context.Context) error {
		_, sawDeadline = ctx.Deadline()
		if healthy {
			return nil
		}
		return errors.New("database is locked")
	}}
	app := fiber.New()
	app.Get("/ready", probes.ReadyHandler)

	status, body := requestReady(t, app)
	if status != http.StatusOK {
		t.Fatalf("健康时状态码 = %d，期望 200", status)
	}
	if body["status"] != "ready" {
		t.Fatalf("健康时响应 = %v，期望 status=ready", body)
	}
	if !sawDeadline {
		t.Fatal("探针没有给数据库调用装超时：库僵死时会跟着挂住")
	}

	healthy = false
	status, body = requestReady(t, app)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("数据库不可用时状态码 = %d，期望 503", status)
	}
	if body["status"] != "not ready" {
		t.Fatalf("数据库不可用时响应 = %v，期望 status=not ready", body)
	}
}

// TestReadyWithoutStore 锁住半启动状态：没接存储时不能宣称就绪。
func TestReadyWithoutStore(t *testing.T) {
	app := fiber.New()
	app.Get("/ready", Probes{}.ReadyHandler)

	if status, _ := requestReady(t, app); status != http.StatusServiceUnavailable {
		t.Fatalf("未接存储时状态码 = %d，期望 503", status)
	}
}

func requestReady(t *testing.T, app *fiber.App) (int, map[string]any) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ready", nil), defaultAppTestConfig)
	if err != nil {
		t.Fatalf("请求 /ready：%v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("关闭响应体：%v", err)
		}
	}()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("解析响应：%v", err)
	}
	return resp.StatusCode, body
}
