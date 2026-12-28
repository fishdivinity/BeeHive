package routers

import (
	"context"
	"net/http"
	"testing"

	"github.com/fishdivinity/beehive/internal/bootstrapadmin"
	"github.com/fishdivinity/beehive/internal/config"
)

func ensureTestAdmin(t *testing.T, env *authTestEnv, email, password string) bootstrapadmin.Result {
	t.Helper()
	values := map[string]string{
		bootstrapadmin.EnvEmail:    email,
		bootstrapadmin.EnvPassword: password,
	}
	res, err := bootstrapadmin.EnsureAdmin(context.Background(), env.store, bootstrapadmin.Options{
		Now:     env.now,
		Getenv:  func(key string) string { return values[key] },
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureAdmin：%v", err)
	}
	return res
}

func TestBootstrapAdminLoginPermissionsAndRegistrationDisabled(t *testing.T) {
	env := newAuthTestEnv(t, func(c *config.Config) { c.RegistrationEnabled = false }, nil)
	const email = "Bootstrap@Example.COM"
	const password = "BootstrapPass!23"
	res := ensureTestAdmin(t, env, "  "+email+"  ", password)
	if !res.Created || res.Email != "bootstrap@example.com" || res.Status != bootstrapadmin.StatusCreatedFromEnv {
		t.Fatalf("bootstrap 结果：%+v", res)
	}

	// 注册开关保持独立：默认关闭时普通注册仍是 403。
	status, parsed, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "other@example.com", "password": "other-pass", "client_type": "web"}, nil)
	if status != http.StatusForbidden || parsed["detail"] != "Registration disabled" {
		t.Fatalf("注册关闭 = %d %v", status, parsed)
	}

	// 用 bootstrap 凭证登录（邮箱大小写归一化），在线响应的 is_admin 与权限均生效。
	status, login, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "BOOTSTRAP@example.com", "password": password, "client_type": "web"}, nil)
	if status != http.StatusOK {
		t.Fatalf("管理员登录 = %d %s", status, raw)
	}
	user, _ := login["user"].(map[string]any)
	if user == nil || user["email"] != "bootstrap@example.com" || user["is_admin"] != true {
		t.Fatalf("管理员登录响应：%v", login)
	}
	scopes, _ := login["scopes"].([]any)
	if len(scopes) != 3 {
		t.Fatalf("web scopes = %v", login["scopes"])
	}
	token, _ := login["access_token"].(string)
	if token == "" {
		t.Fatal("缺少 access_token")
	}
	status, body, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/admin/users", nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("管理员访问 /admin/users = %d %s", status, raw)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 || body["total"] != float64(1) {
		t.Fatalf("用户列表应只有 bootstrap 管理员：%v", body)
	}

	// 错误密码仍是 401。
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "bootstrap@example.com", "password": "wrong-password"}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("错误密码 = %d", status)
	}

	// 重新执行 bootstrap（重启）不改密码、不重复创建。
	again := ensureTestAdmin(t, env, "new-admin@example.com", "NewAdminPass!23")
	if again.Created || again.Status != bootstrapadmin.StatusSkippedExisting {
		t.Fatalf("重复 bootstrap 结果：%+v", again)
	}
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "bootstrap@example.com", "password": password}, nil)
	if status != http.StatusOK {
		t.Fatalf("重启后原管理员密码失效：%d", status)
	}
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "new-admin@example.com", "password": "NewAdminPass!23"}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("重启 env 不应改管理员：%d", status)
	}
}

func TestBootstrapAdminDoesNotChangeNormalRegistrationOrAdminGuard(t *testing.T) {
	env := newAuthTestEnv(t, func(c *config.Config) { c.RegistrationEnabled = true }, nil)
	res := ensureTestAdmin(t, env, "root@example.com", "RootPass!234")
	if !res.Created {
		t.Fatalf("bootstrap 未创建：%+v", res)
	}
	registered := registerUser(t, env.app, "normal@example.com", "web")
	regUser := registered["user"].(map[string]any)
	if regUser["is_admin"] != false || regUser["email"] != "normal@example.com" {
		t.Fatalf("注册用户字段：%v", regUser)
	}
	status, login, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "normal@example.com", "password": "pw123456", "client_type": "web"}, nil)
	if status != http.StatusOK {
		t.Fatalf("普通用户登录 = %d %s", status, raw)
	}
	token := login["access_token"].(string)
	status, _, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/admin/users", nil, bearer(token))
	if status != http.StatusForbidden {
		t.Fatalf("普通用户访问 admin 应 403，实际 %d", status)
	}
}
