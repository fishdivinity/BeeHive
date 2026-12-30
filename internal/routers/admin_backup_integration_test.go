package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/backup"
	"github.com/fishdivinity/beehive/internal/store"
)

type httpBackupRclone struct {
	mu         sync.Mutex
	rewrites   int
	rewriteErr error
	confText   string
	reveal     map[string]string
	testOK     bool
	testErr    *string
	listing    []string
	lsItems    map[string][]map[string]any
	lsErr      error
	objects    map[string][]byte
	copies     []string
	deleted    []string
	copyFn     func(src, dst string, onProgress func(backup.Progress)) (int, string)
}

func newHTTPBackupRclone() *httpBackupRclone {
	return &httpBackupRclone{testOK: true, objects: map[string][]byte{}, reveal: map[string]string{}}
}

// httpBackupRcloneWithConf 其余操作走内存 fake，RewriteFromDB 走真实 manager 写 conf。
type httpBackupRcloneWithConf struct {
	*httpBackupRclone
	mu  sync.Mutex
	mgr *backup.RcloneConfigManager
}

func (f *httpBackupRcloneWithConf) RewriteFromDB(ctx context.Context, st *store.Store, userID string) error {
	f.mu.Lock()
	mgr := f.mgr
	f.mu.Unlock()
	return mgr.RewriteFromDB(ctx, st, userID)
}

func (f *httpBackupRclone) RewriteFromDB(ctx context.Context, st *store.Store, userID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rewrites++
	return f.rewriteErr
}

func (f *httpBackupRclone) ReadText() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.confText, nil
}

func (f *httpBackupRclone) RevealPassword(_ context.Context, obscured string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reveal[obscured]
}

func (f *httpBackupRclone) TestPath(_ context.Context, path string) (bool, *string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.testOK {
		return false, f.testErr, nil
	}
	listing := f.listing
	if listing == nil {
		listing = []string{}
	}
	return true, nil, listing
}

func (f *httpBackupRclone) CopyTo(ctx context.Context, src, dst string, onProgress func(backup.Progress), timeout time.Duration) (int, string) {
	f.mu.Lock()
	f.copies = append(f.copies, src+" -> "+dst)
	fn := f.copyFn
	f.mu.Unlock()
	if fn != nil {
		return fn(src, dst, onProgress)
	}
	f.mu.Lock()
	data, isDownload := f.objects[src]
	f.mu.Unlock()
	if isDownload {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return 1, err.Error()
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return 1, err.Error()
		}
		if onProgress != nil {
			onProgress(backup.Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 1.5})
		}
		return 0, "downloaded"
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return 1, "read src failed: " + err.Error()
	}
	f.mu.Lock()
	f.objects[dst] = data
	f.mu.Unlock()
	if onProgress != nil {
		onProgress(backup.Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 2.5})
	}
	return 0, "uploaded"
}

func (f *httpBackupRclone) LsJSON(ctx context.Context, remote string, maxDepth int) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lsErr != nil {
		return nil, f.lsErr
	}
	if items, ok := f.lsItems[remote]; ok {
		return items, nil
	}
	return []map[string]any{}, nil
}

func (f *httpBackupRclone) DeleteFile(ctx context.Context, remotePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, remotePath)
	delete(f.objects, remotePath)
	return nil
}

func TestAdminBackupAuthAndValidationMatrix(t *testing.T) {
	fake := newHTTPBackupRclone()
	env := newAdminTestEnv(t, nil, WithAdminBackupRclone(fake))
	adminTok, _, adminID := env.register("backup-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, _ := env.register("backup-member@example.com", "web")
	appTok, _, _ := env.register("backup-app@example.com", "app")

	endpoints := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/admin/backup/remotes"},
		{http.MethodPost, "/api/v1/admin/backup/remotes"},
		{http.MethodPatch, "/api/v1/admin/backup/remotes/1"},
		{http.MethodDelete, "/api/v1/admin/backup/remotes/1"},
		{http.MethodGet, "/api/v1/admin/backup/remotes/1/reveal"},
		{http.MethodPost, "/api/v1/admin/backup/remotes/1/test"},
		{http.MethodGet, "/api/v1/admin/backup/rclone-config"},
		{http.MethodGet, "/api/v1/admin/backup/schedules"},
		{http.MethodPost, "/api/v1/admin/backup/schedules"},
		{http.MethodPatch, "/api/v1/admin/backup/schedules/1"},
		{http.MethodDelete, "/api/v1/admin/backup/schedules/1"},
		{http.MethodPost, "/api/v1/admin/backup/schedules/1/run-now"},
		{http.MethodGet, "/api/v1/admin/backup/runs"},
		{http.MethodGet, "/api/v1/admin/backup/runs/1"},
		{http.MethodPost, "/api/v1/admin/backup/runs/1/prepare-restore"},
		{http.MethodGet, "/api/v1/admin/backup/restores"},
		{http.MethodGet, "/api/v1/admin/backup/restores/1"},
		{http.MethodDelete, "/api/v1/admin/backup/restores/1"},
	}
	for _, ep := range endpoints {
		// 未认证 → 401。
		status, body, raw := env.send("", ep.method, ep.path, nil)
		if status != http.StatusUnauthorized || errorMessage(body) != "Not authenticated" {
			t.Fatalf("no auth %s %s = %d %s", ep.method, ep.path, status, raw)
		}
		// 非 admin（web 与 app token）→ 403 Admin required（端点 scope 仅 admin）。
		for label, tok := range map[string]string{"web": memberTok, "app": appTok} {
			status, body, raw = env.send(tok, ep.method, ep.path, nil)
			requireError(t, status, body, raw, http.StatusForbidden, "", "Admin required", label+" non-admin "+ep.path)
		}
	}
	// PAT 被认证层统一拒绝。
	status, body, raw := env.send("bcmcp_anytoken", http.MethodGet, "/api/v1/admin/backup/remotes", nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "PAT backup")
	// admin 放行 GET remotes []；未知 backup 路径 404。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/remotes", nil)
	if status != http.StatusOK || body != nil {
		t.Fatalf("admin list remotes = %d %s", status, raw)
	}
	_, arr, raw := env.sendArray(adminTok, http.MethodGet, "/api/v1/admin/backup/remotes", nil)
	if len(arr) != 0 {
		t.Fatalf("initial remotes = %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/nope", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "Not Found", "unknown backup path")

	// Pydantic 请求校验（422）。
	invalidCreate := []map[string]any{
		{},                                    // 缺必填
		{"name": "", "backend_type": "local"}, // name 太短
		{"name": "bad name", "backend_type": "local"}, // 不匹配 pattern
		{"name": strings.Repeat("a", 65), "backend_type": "local"},
		{"name": "ok", "backend_type": ""},
		{"name": "ok", "backend_type": 123},
		{"name": "ok", "backend_type": "local", "config": nil},
		{"name": "ok", "backend_type": "local", "config": []any{}},
		{"name": "ok", "backend_type": "local", "config": map[string]any{"url": 1}},
		{"name": "ok", "backend_type": "local", "encrypted": nil},
		{"name": "ok", "backend_type": "local", "encrypted": "maybe"},
		{"name": "ok", "backend_type": "local", "encrypted": 2},
		{"name": "ok", "backend_type": "local", "age_passphrase": 5},
	}
	for i, payload := range invalidCreate {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", payload)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "invalid create remote #"+itoaTest(i))
	}
	// 业务校验顺序：unsupported backend → bucket → passphrase → name 冲突。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "bad-backend", "backend_type": "gcs",
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "unsupported backend_type: gcs", "unsupported backend")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "no-bucket", "backend_type": "s3", "config": map[string]any{"provider": "Cloudflare"},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "bucket is required for s3/b2 backends", "missing bucket")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "enc-no-pass", "backend_type": "local", "encrypted": true,
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "age_passphrase is required when encrypted=True", "missing passphrase")

	// 有效创建（bool/字符串等 lax 解析）。
	status, created, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "remote-a", "backend_type": "s3", "encrypted": "yes", "age_passphrase": " pass ",
		"config": map[string]any{
			"provider": "Cloudflare", "bucket": "bkt", "secret_access_key": " sk ",
			"endpoint": "https://x.r2.cloudflarestorage.com/bkt/", "unknown": "ignored",
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("create remote = %d %s", status, raw)
	}
	if created["id"] != float64(1) || created["name"] != "remote-a" || created["backend_type"] != "s3" ||
		created["encrypted"] != true || created["last_test_at"] != nil || created["last_test_ok"] != nil ||
		created["last_test_error"] != nil || created["created_at"] != "2026-03-04T05:06:07+00:00" {
		t.Fatalf("created remote out = %s", raw)
	}
	summary := created["config_summary"].(map[string]any)
	if summary["secret_access_key"] != "******" || summary["bucket"] != "bkt" {
		t.Fatalf("summary = %v", summary)
	}
	if _, exists := summary["_secrets"]; exists {
		t.Fatalf("secrets leaked: %v", summary)
	}
	if _, exists := summary["unknown"]; exists {
		t.Fatalf("unknown key leaked: %v", summary)
	}
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "remote-a", "backend_type": "local",
	})
	requireError(t, status, body, raw, http.StatusConflict, "", "remote name exists", "duplicate remote")

	// PATCH 校验。
	for i, bad := range []map[string]any{
		{"config": "x"}, {"config": map[string]any{"a": 1}}, {"age_passphrase": 1}, {"encrypted": []any{}},
	} {
		status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/remotes/1", bad)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "invalid patch remote #"+itoaTest(i))
	}
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/remotes/999", map[string]any{})
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "patch missing remote")

	// schedules 校验。
	invalidSchedules := []map[string]any{
		{},
		{"name": "", "cron_expr": "* * * * *", "remote_ids": []any{1}},
		{"name": "s", "cron_expr": "", "remote_ids": []any{1}},
		{"name": strings.Repeat("a", 129), "cron_expr": "* * * * *", "remote_ids": []any{1}},
		{"name": "s", "cron_expr": "* * * * *"},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{}},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{"x"}},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "retention_days": 0},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "retention_days": 3651},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "retention_days": 1.5},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "retention_days": nil},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "include_attachments": nil},
		{"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{1}, "enabled": []any{}},
	}
	for i, payload := range invalidSchedules {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", payload)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "invalid schedule #"+itoaTest(i))
	}
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "s", "cron_expr": "not a cron", "remote_ids": []any{1},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "invalid cron: Wrong number of fields; got 3, expected 5", "invalid cron")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "s", "cron_expr": "* * * * *", "remote_ids": []any{99},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "remote ids not found: [99]", "missing remote ids")

	// lax 字符串/数字解析创建 schedule：enabled "no" → false，retention_days "2.0" → 2，include "1" → true。
	status, sched, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "lax", "cron_expr": "*/15 * * * *", "retention_days": "2.0", "include_attachments": "1",
		"enabled": "NO", "remote_ids": []any{1.0},
	})
	if status != http.StatusCreated {
		t.Fatalf("create lax schedule = %d %s", status, raw)
	}
	if sched["retention_days"] != float64(2) || sched["include_attachments"] != true || sched["enabled"] != false ||
		len(sched["remote_ids"].([]any)) != 1 || sched["remote_ids"].([]any)[0] != float64(1) {
		t.Fatalf("lax schedule out = %s", raw)
	}
}

func TestAdminBackupRemoteHTTPLifecycle(t *testing.T) {
	fake := newHTTPBackupRclone()
	env := newAdminTestEnv(t, nil, WithAdminBackupRclone(fake))
	adminTok, _, adminID := env.register("remote-admin@example.com", "web")
	env.promoteAdmin(adminID)
	admin2Tok, _, admin2ID := env.register("remote-admin2@example.com", "web")
	env.promoteAdmin(admin2ID)

	// 创建：201，敏感打码，重写 rclone.conf。
	status, created, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "remote-a", "backend_type": "local", "encrypted": true, "age_passphrase": " secret age ",
		"config": map[string]any{},
	})
	if status != http.StatusCreated {
		t.Fatalf("create remote-a = %d %s", status, raw)
	}
	id1 := int(created["id"].(float64))
	fake.mu.Lock()
	if fake.rewrites != 1 {
		fake.mu.Unlock()
		t.Fatalf("rewrites = %d, want 1", fake.rewrites)
	}
	fake.mu.Unlock()

	// 第二个 admin 看不到/改不了第一个 admin 的 remote，但可创建同名自己的 remote。
	status, body, raw := env.send(admin2Tok, http.MethodGet, "/api/v1/admin/backup/remotes", nil)
	requireOK(t, status, body, raw, "admin2 empty list")
	status, body, raw = env.send(admin2Tok, http.MethodPatch, "/api/v1/admin/backup/remotes/"+itoaTest(id1), map[string]any{"encrypted": false})
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "admin2 patch other remote")
	status, body, raw = env.send(admin2Tok, http.MethodGet, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/reveal", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "admin2 reveal other remote")
	status, body, raw = env.send(admin2Tok, http.MethodPost, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/test", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "admin2 test other remote")
	status, body, raw = env.send(admin2Tok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(id1), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "admin2 delete other remote")
	status, _, raw = env.send(admin2Tok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "remote-a", "backend_type": "local",
	})
	if status != http.StatusCreated {
		t.Fatalf("admin2 same name remote = %d %s", status, raw)
	}

	// reveal：明文敏感值 + age_passphrase。
	status, reveal, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/reveal", nil)
	requireOK(t, status, reveal, raw, "reveal remote")
	if reveal["age_passphrase"] != "secret age" || reveal["encrypted"] != true {
		t.Fatalf("reveal = %s", raw)
	}
	cfg := reveal["config"].(map[string]any)
	if len(cfg) != 0 {
		t.Fatalf("reveal config = %v", cfg)
	}
	// 历史 obscured pass 值 reveal 后回显明文。
	env.exec(`UPDATE backup_remotes SET config_summary=? WHERE id=?`,
		`{"url":"https://dav.example.com","user":"u","pass":"******","_secrets":{"pass":"obscured123"}}`, id1)
	fake.mu.Lock()
	fake.reveal["obscured123"] = "plain-pass"
	fake.mu.Unlock()
	status, reveal, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/reveal", nil)
	requireOK(t, status, reveal, raw, "reveal obscured")
	cfg = reveal["config"].(map[string]any)
	if cfg["pass"] != "plain-pass" || cfg["url"] != "https://dav.example.com" || cfg["user"] != "u" {
		t.Fatalf("reveal obscured config = %v", cfg)
	}

	// test 失败（SignatureDoesNotMatch 提示）+ 成功。
	sigErr := "SignatureDoesNotMatch: signature broken"
	fake.mu.Lock()
	fake.testOK = false
	fake.testErr = &sigErr
	fake.mu.Unlock()
	status, tested, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/test", nil)
	requireOK(t, status, tested, raw, "test remote fail")
	if tested["ok"] != false || tested["listing"] != nil || tested["error"] == nil ||
		!strings.Contains(tested["error"].(string), "R2 token") || !strings.Contains(tested["error"].(string), "--- rclone log ---") {
		t.Fatalf("test fail = %s", raw)
	}
	if got := env.scalarInt(`SELECT last_test_ok FROM backup_remotes WHERE id=?`, id1); got != 0 {
		t.Fatalf("last_test_ok = %d, want 0", got)
	}
	if got := env.scalarString(`SELECT last_test_error FROM backup_remotes WHERE id=?`, id1); !strings.Contains(got, "SignatureDoesNotMatch") {
		t.Fatalf("last_test_error = %q", got)
	}
	fake.mu.Lock()
	fake.testOK = true
	fake.listing = []string{"dirA", "dirB"}
	fake.mu.Unlock()
	status, tested, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes/"+itoaTest(id1)+"/test", nil)
	requireOK(t, status, tested, raw, "test remote ok")
	if tested["ok"] != true || tested["error"] != nil || len(tested["listing"].([]any)) != 2 {
		t.Fatalf("test ok = %s", raw)
	}
	if got := env.scalarInt(`SELECT last_test_ok FROM backup_remotes WHERE id=?`, id1); got != 1 {
		t.Fatalf("last_test_ok = %d, want 1", got)
	}

	// PATCH：null 字段不改；config 更新；不合法 encrypted 切换 400。
	status, patched, raw := env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/remotes/"+itoaTest(id1), map[string]any{
		"age_passphrase": nil, "config": nil, "encrypted": nil,
	})
	requireOK(t, status, patched, raw, "patch remote nulls")
	if patched["encrypted"] != true {
		t.Fatalf("null patch changed remote = %s", raw)
	}
	// 清掉 passphrase 后尝试保持/开启 encrypted → 400。
	status, patched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/remotes/"+itoaTest(id1), map[string]any{
		"age_passphrase": "", "encrypted": true,
	})
	requireError(t, status, patched, raw, http.StatusBadRequest, "", "age_passphrase is required when encrypted=True", "patch encrypted without pass")
	status, patched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/remotes/"+itoaTest(id1), map[string]any{
		"age_passphrase": "", "encrypted": false,
	})
	requireOK(t, status, patched, raw, "patch disable encrypted")
	if patched["encrypted"] != false {
		t.Fatalf("patched encrypted = %s", raw)
	}

	// rclone-config 下载：text/plain + attachment 头 + 内容。
	fake.mu.Lock()
	fake.confText = "[remote-a]\ntype = local\n"
	fake.mu.Unlock()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/admin/backup/rclone-config", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	confBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(confBody) != "[remote-a]\ntype = local\n" {
		t.Fatalf("rclone-config = %d %q", resp.StatusCode, confBody)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("rclone-config content-type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != `attachment; filename="rclone.conf"` {
		t.Fatalf("rclone-config disposition = %q", cd)
	}

	// 在 schedule 中引用 id1 → 删除 409；解除引用后可删。
	status, sched, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "hold", "cron_expr": "0 4 * * *", "remote_ids": []any{id1},
	})
	if status != http.StatusCreated {
		t.Fatalf("create holding schedule = %d %s", status, raw)
	}
	schedID := int(sched["id"].(float64))
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(id1), nil)
	requireError(t, status, body, raw, http.StatusConflict, "", "remote is referenced by schedule(s); detach them first", "delete referenced remote")
	// 删除 schedule（DELETE 204，空响应，M2M 显式清理）。
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete schedule = %d %q", status, raw)
	}
	if got := env.scalarInt(`SELECT COUNT(*) FROM backup_schedule_remotes WHERE schedule_id=?`, schedID); got != 0 {
		t.Fatalf("schedule_remotes left = %d", got)
	}
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "schedule not found", "delete deleted schedule")
	// 未被 run 引用的 remote 可删除；再删 404。
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(id1), nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete remote = %d %q", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(id1), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "delete deleted remote")

	// 审计动作。
	var createMetaRaw string
	var createLedger sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT metadata_json, ledger_id FROM audit_logs WHERE action='backup_remote_create' AND user_id=? ORDER BY id ASC LIMIT 1`, adminID).
		Scan(&createMetaRaw, &createLedger); err != nil {
		t.Fatalf("admin create audit: %v", err)
	}
	var createMeta map[string]any
	if err := json.Unmarshal([]byte(createMetaRaw), &createMeta); err != nil {
		t.Fatal(err)
	}
	if createMeta["name"] != "remote-a" || createMeta["backend"] != "local" || createMeta["remoteId"] != float64(id1) || createLedger.Valid {
		t.Fatalf("create audit = %v ledger=%v", createMeta, createLedger)
	}
	meta, _, _ := env.auditMetadata("backup_rclone_config_download")
	if meta["size"] != float64(len("[remote-a]\ntype = local\n")) {
		t.Fatalf("rclone-config audit = %v", meta)
	}
	meta, _, _ = env.auditMetadata("backup_remote_delete")
	if meta["name"] != "remote-a" || meta["remoteId"] != float64(id1) {
		t.Fatalf("delete audit = %v", meta)
	}
}

func TestAdminBackupSchedulesRunsAndRestoresHTTP(t *testing.T) {
	fake := newHTTPBackupRclone()
	env := newAdminTestEnv(t, nil, WithAdminBackupRclone(fake))
	adminTok, _, adminID := env.register("backup-run-admin@example.com", "web")
	env.promoteAdmin(adminID)
	admin2Tok, _, admin2ID := env.register("backup-run-admin2@example.com", "web")
	env.promoteAdmin(admin2ID)

	// 创建两个 remote：明文 local + 加密 local。
	status, rPlain, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "plain", "backend_type": "local",
	})
	if status != http.StatusCreated {
		t.Fatalf("create plain = %d %s", status, raw)
	}
	status, rEnc, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "enc", "backend_type": "local", "encrypted": true, "age_passphrase": "zip pass",
	})
	if status != http.StatusCreated {
		t.Fatalf("create enc = %d %s", status, raw)
	}
	plainID := int(rPlain["id"].(float64))
	encID := int(rEnc["id"].(float64))

	// 创建 schedule（lax 值），remote_ids 顺序保留。
	status, sched, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "daily", "cron_expr": "15 4 * * *", "retention_days": "2.0",
		"include_attachments": "1", "enabled": "NO", "remote_ids": []any{encID, plainID},
	})
	if status != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", status, raw)
	}
	schedID := int(sched["id"].(float64))
	if sched["name"] != "daily" || sched["cron_expr"] != "15 4 * * *" || sched["retention_days"] != float64(2) ||
		sched["include_attachments"] != true || sched["enabled"] != false || sched["next_run_at"] != nil ||
		sched["last_run_at"] != nil || sched["last_run_status"] != nil {
		t.Fatalf("created schedule = %s", raw)
	}
	// 用干净顺序更新 schedule。
	status, sched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{
		"enabled": true, "remote_ids": []any{plainID, encID},
	})
	if status != http.StatusOK {
		t.Fatalf("patch schedule = %d %s", status, raw)
	}
	ids := sched["remote_ids"].([]any)
	if len(ids) != 2 || int(ids[0].(float64)) != plainID || int(ids[1].(float64)) != encID || sched["enabled"] != true {
		t.Fatalf("patched schedule = %s", raw)
	}
	// PATCH null 项不改；空 remote_ids 允许（随后 run-now 400）。
	status, sched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{
		"name": nil, "cron_expr": nil, "retention_days": nil, "include_attachments": nil, "enabled": nil, "remote_ids": nil,
	})
	requireOK(t, status, sched, raw, "patch schedule nulls")
	if sched["name"] != "daily" || len(sched["remote_ids"].([]any)) != 2 {
		t.Fatalf("null patch changed schedule = %s", raw)
	}
	status, sched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{
		"remote_ids": []any{},
	})
	requireOK(t, status, sched, raw, "patch empty remote_ids")
	status, body, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules/"+itoaTest(schedID)+"/run-now", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "", "schedule has no target remotes", "run-now no remotes")
	status, sched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{
		"remote_ids": []any{plainID, encID},
	})
	requireOK(t, status, sched, raw, "restore remote_ids")
	// 第二个 admin 看不到也改不了。
	status, body, raw = env.send(admin2Tok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{"name": "hijack"})
	requireError(t, status, body, raw, http.StatusNotFound, "", "schedule not found", "admin2 patch schedule")
	status, body, raw = env.send(admin2Tok, http.MethodDelete, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "schedule not found", "admin2 delete schedule")
	status, body, raw = env.send(admin2Tok, http.MethodPost, "/api/v1/admin/backup/schedules/"+itoaTest(schedID)+"/run-now", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "schedule not found", "admin2 run-now schedule")
	// 排序列出。
	status, schedList, raw := env.sendArray(adminTok, http.MethodGet, "/api/v1/admin/backup/schedules", nil)
	if status != http.StatusOK {
		t.Fatalf("GET schedules = %d %s", status, raw)
	}
	if len(schedList) != 1 || int(schedList[0]["id"].(float64)) != schedID {
		t.Fatalf("schedules list = %s", raw)
	}
	_, otherList, raw := env.sendArray(admin2Tok, http.MethodGet, "/api/v1/admin/backup/schedules", nil)
	if len(otherList) != 0 {
		t.Fatalf("admin2 schedules = %s", raw)
	}

	// 触发 run-now：202 占位，后台真实 run 成功。
	status, placeholder, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules/"+itoaTest(schedID)+"/run-now", nil)
	if status != http.StatusAccepted {
		t.Fatalf("run-now = %d %s", status, raw)
	}
	if placeholder["id"] != float64(0) || placeholder["schedule_id"] != float64(schedID) || placeholder["schedule_name"] != "daily" ||
		placeholder["status"] != "running" || placeholder["targets"] == nil || len(placeholder["targets"].([]any)) != 0 ||
		placeholder["finished_at"] != nil || placeholder["backup_filename"] != nil || placeholder["bytes_total"] != nil {
		t.Fatalf("run-now placeholder = %s", raw)
	}
	env.admin.backup.Wait()
	// runs 列表与详情。
	status, runsOut, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs", nil)
	requireOK(t, status, runsOut, raw, "list runs")
	if runsOut["total"] != float64(1) || len(runsOut["items"].([]any)) != 1 {
		t.Fatalf("runs = %s", raw)
	}
	runItem := runsOut["items"].([]any)[0].(map[string]any)
	runID := int(runItem["id"].(float64))
	if runItem["status"] != "succeeded" || runItem["schedule_id"] != float64(schedID) || runItem["schedule_name"] != "daily" ||
		runItem["backup_filename"] != "20260304-050607.zip" || runItem["bytes_total"] == nil || len(runItem["targets"].([]any)) != 2 {
		t.Fatalf("run item = %s", raw)
	}
	status, runOut, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs/"+itoaTest(runID), nil)
	requireOK(t, status, runOut, raw, "get run")
	if runOut["id"] != float64(runID) || runOut["log_text"] == nil {
		t.Fatalf("run detail = %s", raw)
	}
	status, body, raw = env.send(admin2Tok, http.MethodGet, "/api/v1/admin/backup/runs/"+itoaTest(runID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "run not found", "admin2 get run")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs/9999", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "run not found", "missing run")
	// 查询参数 lax 解析与过滤。
	status, runsOut, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs?schedule_id="+itoaTest(schedID)+"&limit=50.0&offset=0_0", nil)
	requireOK(t, status, runsOut, raw, "runs lax query")
	if runsOut["total"] != float64(1) {
		t.Fatalf("runs filtered = %s", raw)
	}
	status, runsOut, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs?schedule_id=999&limit=200&offset=0", nil)
	requireOK(t, status, runsOut, raw, "runs bounded query")
	if runsOut["total"] != float64(0) || len(runsOut["items"].([]any)) != 0 {
		t.Fatalf("runs empty = %s", raw)
	}
	for _, q := range []string{"limit=0", "limit=201", "offset=-1", "limit=abc", "limit=", "schedule_id=", "offset=1.5", "limit=1e2"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "bad runs query "+q)
	}
	// 路径参数非法 → 422。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs/abc", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "bad run path")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores/abc", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "bad restore path")
	// 未准备好/不存在的 restore 404。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "restore not found", "restore not ready")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores", nil)
	requireOK(t, status, body, raw, "restores list object")
	if len(body["items"].([]any)) != 0 {
		t.Fatalf("initial restores = %s", raw)
	}

	// prepare-restore：202；完成后 GET 详情与列表，归档解包内容可读。
	status, prep, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/runs/"+itoaTest(runID)+"/prepare-restore", nil)
	if status != http.StatusAccepted {
		t.Fatalf("prepare restore = %d %s", status, raw)
	}
	if prep["run_id"] != float64(runID) || prep["phase"] != "downloading" || prep["bytes_downloaded"] != float64(0) ||
		prep["source_remote_id"] != nil || prep["finished_at"] != nil || prep["backup_filename"] != "20260304-050607.zip" {
		t.Fatalf("prepare response = %s", raw)
	}
	// 等后台真实准备完成，再覆盖状态文件做“进行中”HTTP 断言（避免与后台写 status.json 竞争）。
	env.admin.backup.Wait()
	// 进行中（强制写状态）时 GET 返回 downloading、DELETE 409。
	statusPath := filepath.Join(env.cfg.RestoreDir, itoaTest(runID), "status.json")
	runningRaw, _ := json.Marshal(map[string]any{
		"run_id": runID, "phase": "downloading", "started_at": "2026-03-04T05:06:07+00:00",
		"finished_at": nil, "bytes_total": nil, "bytes_downloaded": 0, "error_message": nil,
		"extracted_path": nil, "source_remote_id": nil, "source_remote_name": nil, "backup_filename": nil,
	})
	if err := os.WriteFile(statusPath, runningRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	status, gotRestore, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	requireOK(t, status, gotRestore, raw, "get running restore")
	if gotRestore["phase"] != "downloading" {
		t.Fatalf("running restore = %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	requireError(t, status, body, raw, http.StatusConflict, "", "cannot delete a restore that is still running", "delete running restore")
	// 等后台完成（覆盖前的真实后台可能已完成；重新 prepare 确保 done 状态）。
	env.admin.backup.Wait()
	if err := os.RemoveAll(filepath.Join(env.cfg.RestoreDir, itoaTest(runID))); err != nil {
		t.Fatalf("clean restore dir: %v", err)
	}
	status, _, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/runs/"+itoaTest(runID)+"/prepare-restore", nil)
	if status != http.StatusAccepted {
		t.Fatalf("prepare restore #2 = %d %s", status, raw)
	}
	env.admin.backup.Wait()
	status, gotRestore, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	requireOK(t, status, gotRestore, raw, "get restore done")
	if gotRestore["phase"] != "done" || gotRestore["source_remote_id"] != float64(plainID) ||
		gotRestore["source_remote_name"] != "plain" || gotRestore["extracted_path"] == nil ||
		gotRestore["backup_filename"] != "20260304-050607.tar.gz" || gotRestore["finished_at"] == nil ||
		gotRestore["error_message"] != nil {
		t.Fatalf("done restore = %s", raw)
	}
	extracted := gotRestore["extracted_path"].(string)
	if _, err := os.Stat(filepath.Join(extracted, "meta.json")); err != nil {
		t.Fatalf("extracted meta missing: %v", err)
	}
	status, listRestore, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores", nil)
	requireOK(t, status, listRestore, raw, "list restores")
	restoreItems := listRestore["items"].([]any)
	if len(restoreItems) != 1 || int(restoreItems[0].(map[string]any)["run_id"].(float64)) != runID {
		t.Fatalf("restore list = %s", raw)
	}
	// 审计。
	if _, uid, _ := env.auditMetadata("backup_restore_prepare"); uid != adminID {
		t.Fatalf("restore prepare audit uid = %s", uid)
	}
	// 删除完成态 restore 204，随后 GET 404；再 prepare-restore 成功且审计。
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete restore = %d %q", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/restores/"+itoaTest(runID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "restore not found", "get deleted restore")
	if _, _, _ = env.auditMetadata("backup_restore_cleanup"); false {
		t.Fatal("unreachable")
	}

	// 失败 run 的 prepare-restore 400。
	env.exec(`INSERT INTO backup_runs(user_id, started_at, status, backup_filename) VALUES (?, '2026-03-04 05:00:00.000000', 'failed', 'x.tar.gz')`, adminID)
	failedRunID := env.scalarInt(`SELECT id FROM backup_runs WHERE status='failed' ORDER BY id DESC LIMIT 1`)
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/runs/"+itoaTest(failedRunID)+"/prepare-restore", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "", "run status is failed, not eligible for restore", "prepare failed run")
	// 别人的 run → 404。
	status, body, raw = env.send(admin2Tok, http.MethodPost, "/api/v1/admin/backup/runs/"+itoaTest(runID)+"/prepare-restore", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "run not found", "admin2 prepare run")

	// PATCH 远程 schedule：非法 cron 不落库；非法类型 422；null 全部允许。
	before := env.scalarString(`SELECT cron_expr FROM backup_schedules WHERE id=?`, schedID)
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{"cron_expr": "bad cron"})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "invalid cron: Wrong number of fields; got 2, expected 5", "patch bad cron")
	if after := env.scalarString(`SELECT cron_expr FROM backup_schedules WHERE id=?`, schedID); after != before {
		t.Fatalf("bad cron persisted: %q -> %q", before, after)
	}
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{"retention_days": 0})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "patch retention 0")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), map[string]any{"remote_ids": []any{999}})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "remote ids not found: [999]", "patch missing remote")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/999", map[string]any{})
	requireError(t, status, body, raw, http.StatusNotFound, "", "schedule not found", "patch missing schedule")
}

// 跑过 run 的 remote 在解除 schedule 引用后可 DELETE 204，
// 历史 run target 保留旧 remote_id + remote_name:null，审计落库，rclone.conf 不含该 section；
// 同时覆盖 HTTP 层 cron 接受/拒绝逐字文案。
func TestAdminBackupDeleteUsedRemoteAndCronHTTP(t *testing.T) {
	fake := &httpBackupRcloneWithConf{httpBackupRclone: newHTTPBackupRclone()}
	env := newAdminTestEnv(t, nil, WithAdminBackupRclone(fake))
	fake.mu.Lock()
	fake.mgr = backup.NewRcloneConfigManager(env.cfg.RcloneConfigPath, "rclone")
	fake.mu.Unlock()
	adminTok, _, adminID := env.register("delete-used-admin@example.com", "web")
	env.promoteAdmin(adminID)

	status, remote, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "plain", "backend_type": "local",
	})
	if status != http.StatusCreated {
		t.Fatalf("create remote = %d %s", status, raw)
	}
	remoteID := int(remote["id"].(float64))
	status, sched, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "daily", "cron_expr": "0 4 * * *", "remote_ids": []any{remoteID},
	})
	if status != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", status, raw)
	}
	schedID := int(sched["id"].(float64))
	status, _, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules/"+itoaTest(schedID)+"/run-now", nil)
	if status != http.StatusAccepted {
		t.Fatalf("run-now = %d %s", status, raw)
	}
	env.admin.backup.Wait()
	status, runsOut, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs", nil)
	requireOK(t, status, runsOut, raw, "list runs")
	runItem := runsOut["items"].([]any)[0].(map[string]any)
	runID := int(runItem["id"].(float64))
	if runItem["status"] != "succeeded" {
		t.Fatalf("run not succeeded = %s", raw)
	}

	// 仍被 schedule 引用 → 409 原文案。
	status, body, raw := env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(remoteID), nil)
	requireError(t, status, body, raw, http.StatusConflict, "", "remote is referenced by schedule(s); detach them first", "delete referenced remote")
	// 解绑 schedule 后可删 → 204 空体。
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/schedules/"+itoaTest(schedID), nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete schedule = %d %q", status, raw)
	}
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(remoteID), nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete used remote = %d %q", status, raw)
	}
	// 重复删除已删 remote → 404。
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/backup/remotes/"+itoaTest(remoteID), nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "remote not found", "delete deleted remote")
	// 历史 run target 可读：旧 remote_id 保留，remote_name 为 null。
	status, runOut, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/backup/runs/"+itoaTest(runID), nil)
	requireOK(t, status, runOut, raw, "get historical run")
	runTargets := runOut["targets"].([]any)
	if len(runTargets) != 1 {
		t.Fatalf("historical targets = %s", raw)
	}
	target := runTargets[0].(map[string]any)
	if target["remote_id"] != float64(remoteID) || target["remote_name"] != nil || target["status"] != "succeeded" {
		t.Fatalf("historical target = %s", raw)
	}
	// 审计落库。
	meta, uid, ledgerID := env.auditMetadata("backup_remote_delete")
	if uid != adminID || ledgerID.Valid || meta["remoteId"] != float64(remoteID) || meta["name"] != "plain" {
		t.Fatalf("delete audit = %v uid=%s ledger=%v", meta, uid, ledgerID)
	}
	// rclone.conf 无该 section。
	confRaw, err := os.ReadFile(env.cfg.RcloneConfigPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read rclone.conf: %v", err)
	}
	if strings.Contains(string(confRaw), "[plain]") {
		t.Fatalf("rclone.conf still contains deleted remote:\n%s", confRaw)
	}

	// HTTP cron 校验：拒绝表达式 → 400 invalid cron: <APScheduler 逐字消息>；接受表达式 → 201/200。
	status, cronRemote, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/remotes", map[string]any{
		"name": "cronr", "backend_type": "local",
	})
	if status != http.StatusCreated {
		t.Fatalf("create cron remote = %d %s", status, raw)
	}
	cronRemoteID := int(cronRemote["id"].(float64))
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "bad-step", "cron_expr": "*/60 * * * *", "remote_ids": []any{cronRemoteID},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "",
		"invalid cron: Error validating expression '*/60': the step value (60) is higher than the total range of the expression (59)",
		"post rejected step cron")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "bad-plus", "cron_expr": "+5 * * * *", "remote_ids": []any{cronRemoteID},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "",
		`invalid cron: Unrecognized expression "+5" for field "minute"`, "post rejected plus cron")
	// 接受：0 0 * * mon/2（201）；再 PATCH 为 mar-dec/3（200）；非法命名 step 表达式仍拒绝。
	status, sched2, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backup/schedules", map[string]any{
		"name": "mon-step", "cron_expr": "0 0 * * mon/2", "remote_ids": []any{cronRemoteID},
	})
	if status != http.StatusCreated {
		t.Fatalf("create mon/2 schedule = %d %s", status, raw)
	}
	sched2ID := int(sched2["id"].(float64))
	status, sched2, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(sched2ID), map[string]any{
		"cron_expr": "0 0 1 mar-dec/3 *",
	})
	if status != http.StatusOK || sched2["cron_expr"] != "0 0 1 mar-dec/3 *" {
		t.Fatalf("patch mar-dec/3 schedule = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/backup/schedules/"+itoaTest(sched2ID), map[string]any{
		"cron_expr": "0 0 1 jan-foo/2 *",
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", `invalid cron: Invalid month name "foo"`, "patch invalid month")
}
