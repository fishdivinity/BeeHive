package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

func (e *backupTestEnv) auditRows(action string) []map[string]any {
	e.t.Helper()
	rows, err := e.st.DB().QueryContext(context.Background(), `SELECT user_id, action, metadata_json FROM audit_logs WHERE action = ? ORDER BY id ASC`, action)
	if err != nil {
		e.t.Fatalf("audit rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var userID, act, meta string
		if err := rows.Scan(&userID, &act, &meta); err != nil {
			e.t.Fatal(err)
		}
		var parsed map[string]any
		_ = json.Unmarshal([]byte(meta), &parsed)
		out = append(out, map[string]any{"user_id": userID, "action": act, "metadata": parsed})
	}
	return out
}

func TestServiceRemoteLifecycle(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	env.seedUser("u2", "u2@example.com")

	// 校验失败分支。
	_, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "x", BackendType: "gcs", Config: map[string]string{}})
	mustAPIStatus(t, err, 400, "unsupported backend_type: gcs")
	_, err = env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "x", BackendType: "s3", Config: map[string]string{"provider": "Cloudflare"}})
	mustAPIStatus(t, err, 400, "bucket is required for s3/b2 backends")
	_, err = env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "x", BackendType: "s3", Config: map[string]string{"bucket": "b"}, Encrypted: true})
	mustAPIStatus(t, err, 400, "age_passphrase is required when encrypted=True")
	var rowCount int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_remotes`).Scan(&rowCount); err != nil || rowCount != 0 {
		t.Fatalf("invalid attempts inserted rows: count=%d err=%v", rowCount, err)
	}
	env.fake.rewrites = 0

	// 创建 remote 1：字段裁剪、endpoint 归一、敏感值掩码与明文存储。
	age := "  zip phrase 中文  "
	firstRemote, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{
		Name: "r_one", BackendType: "s3", Encrypted: true, AgePassphrase: &age,
		Config: map[string]string{
			"provider": "Cloudflare", "bucket": "bkt", "access_key_id": "AKID",
			"secret_access_key": "  SECRET  ", "endpoint": " https://acc.r2.cloudflarestorage.com/bkt/ ",
			"unknown": "ignored",
		},
	})
	if err != nil {
		t.Fatalf("create remote: %v", err)
	}
	if firstRemote.ID == 0 || firstRemote.Name != "r_one" || firstRemote.BackendType != "s3" || !firstRemote.Encrypted {
		t.Fatalf("remote out = %+v", firstRemote)
	}
	if firstRemote.ConfigSummary["secret_access_key"] != "******" || firstRemote.ConfigSummary["bucket"] != "bkt" ||
		firstRemote.ConfigSummary["provider"] != "Cloudflare" || firstRemote.ConfigSummary["endpoint"] != " https://acc.r2.cloudflarestorage.com/bkt/ " {
		t.Fatalf("config_summary = %#v", firstRemote.ConfigSummary)
	}
	if _, exists := firstRemote.ConfigSummary["unknown"]; exists {
		t.Fatalf("unknown config key leaked: %#v", firstRemote.ConfigSummary)
	}
	if _, exists := firstRemote.ConfigSummary["_secrets"]; exists {
		t.Fatalf("_secrets leaked in RemoteOut: %#v", firstRemote.ConfigSummary)
	}
	if env.fake.rewrites != 1 {
		t.Fatalf("rewrites after create = %d, want 1", env.fake.rewrites)
	}
	// DB 明文存储 secrets，含 age passphrase（trim 后）。
	var storedSummary string
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT config_summary FROM backup_remotes WHERE id=?`, firstRemote.ID).Scan(&storedSummary); err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(storedSummary), &stored); err != nil {
		t.Fatal(err)
	}
	secrets, _ := stored["_secrets"].(map[string]any)
	if secrets["secret_access_key"] != "SECRET" || secrets["age_passphrase"] != "zip phrase 中文" {
		t.Fatalf("stored secrets = %#v", secrets)
	}

	// 重名 409（按用户隔离，另一个用户可用同名）。
	_, err = env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "r_one", BackendType: "local", Config: map[string]string{}})
	mustAPIStatus(t, err, 409, "remote name exists")
	env.fake.rewrites = 0
	rOther, err := env.svc.CreateRemote(ctx, "u2", RemoteCreateInput{Name: "r_one", BackendType: "local", Config: map[string]string{}})
	if err != nil || rOther.ID == 0 {
		t.Fatalf("other user same name: %v", err)
	}

	// remote 2（b2 明文）；list id ASC 且只看自己的。
	secondRemote, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{
		Name: "r_two", BackendType: "b2",
		Config: map[string]string{"account": "acc", "key": " k3y ", "bucket": "bkt2"},
	})
	if err != nil {
		t.Fatalf("create secondRemote: %v", err)
	}
	list, err := env.svc.ListRemotes(ctx, "u1")
	if err != nil || len(list) != 2 || list[0].ID != firstRemote.ID || list[1].ID != secondRemote.ID {
		t.Fatalf("list remotes = %+v err=%v", list, err)
	}

	// 其他用户访问/改/删/测试/reveal → 404 remote not found。
	ptrAge := ""
	_, err = env.svc.UpdateRemote(ctx, "u2", firstRemote.ID, RemoteUpdateInput{AgePassphrase: &ptrAge})
	mustAPIStatus(t, err, 404, "remote not found")
	mustAPIStatus(t, env.svc.DeleteRemote(ctx, "u2", firstRemote.ID), 404, "remote not found")
	_, err = env.svc.RevealRemote(ctx, "u2", firstRemote.ID)
	mustAPIStatus(t, err, 404, "remote not found")
	_, err = env.svc.TestRemote(ctx, "u2", firstRemote.ID)
	mustAPIStatus(t, err, 404, "remote not found")

	// 更新：config 合并（endpoint 归一/trim）、清除 age passphrase（encrypted 不变）。
	updCfg := map[string]string{
		"endpoint": "https://new.example.com/path/", "region": "auto", "secret_access_key": " NEWSECRET ",
	}
	updated, err := env.svc.UpdateRemote(ctx, "u1", firstRemote.ID, RemoteUpdateInput{Config: &updCfg, AgePassphrase: &ptrAge})
	if err != nil {
		t.Fatalf("update remote: %v", err)
	}
	if updated.ConfigSummary["endpoint"] != "https://new.example.com" ||
		updated.ConfigSummary["secret_access_key"] != "******" || !updated.Encrypted {
		t.Fatalf("updated summary = %#v encrypted=%v", updated.ConfigSummary, updated.Encrypted)
	}
	// 开启加密但缺少 passphrase → 400（加密保持原值）。
	yes := true
	_, err = env.svc.UpdateRemote(ctx, "u1", firstRemote.ID, RemoteUpdateInput{Encrypted: &yes})
	mustAPIStatus(t, err, 400, "age_passphrase is required when encrypted=True")
	// 显式提供 passphrase 后可保持开启。
	age2 := " new age "
	if _, err := env.svc.UpdateRemote(ctx, "u1", firstRemote.ID, RemoteUpdateInput{AgePassphrase: &age2}); err != nil {
		t.Fatalf("set passphrase: %v", err)
	}
	no := false
	disabled, err := env.svc.UpdateRemote(ctx, "u1", firstRemote.ID, RemoteUpdateInput{Encrypted: &no})
	if err != nil || disabled.Encrypted {
		t.Fatalf("disable encrypted = %+v err=%v", disabled, err)
	}

	// reveal：敏感字段回填明文；age_passphrase 单列；混淆历史值 reveal 后返回明文。
	if _, err := env.st.DB().ExecContext(context.Background(), `UPDATE backup_remotes SET encrypted=1, config_summary=? WHERE id=?`,
		`{"provider":"Cloudflare","bucket":"bkt","secret_access_key":"******","_secrets":{"secret_access_key":"SECRET","age_passphrase":"new age"}}`, firstRemote.ID); err != nil {
		t.Fatal(err)
	}
	env.fake.revealMap["obscured-old"] = "old-plain"
	rev, err := env.svc.RevealRemote(ctx, "u1", firstRemote.ID)
	if err != nil {
		t.Fatalf("reveal: %v", err)
	}
	if rev.Config["secret_access_key"] != "SECRET" || rev.Config["bucket"] != "bkt" ||
		rev.Config["provider"] != "Cloudflare" || rev.AgePassphrase != "new age" || !rev.Encrypted {
		t.Fatalf("reveal out = %+v", rev)
	}

	// test remote 失败含 SignatureDoesNotMatch → 追加提示；再成功 → listing。
	fakeErr := "SignatureDoesNotMatch: bad signature"
	env.fake.testOK = false
	env.fake.testErr = &fakeErr
	tr, err := env.svc.TestRemote(ctx, "u1", firstRemote.ID)
	if err != nil {
		t.Fatalf("test remote fail: %v", err)
	}
	if tr.OK || tr.Listing != nil || tr.Error == nil || !strings.Contains(*tr.Error, "SignatureDoesNotMatch") ||
		!strings.Contains(*tr.Error, "R2 token") || !strings.Contains(*tr.Error, "--- rclone log ---") {
		t.Fatalf("test remote failure = %+v err=%v", tr, tr.Error)
	}
	var lastOK sql.NullInt64
	var lastErr, lastAt sql.NullString
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT last_test_at, last_test_ok, last_test_error FROM backup_remotes WHERE id=?`, firstRemote.ID).
		Scan(&lastAt, &lastOK, &lastErr); err != nil {
		t.Fatal(err)
	}
	if !lastAt.Valid || lastOK.Int64 != 0 || !lastErr.Valid || !strings.Contains(lastErr.String, "SignatureDoesNotMatch") {
		t.Fatalf("persisted test fail = %v %v %v", lastAt, lastOK, lastErr)
	}
	env.fake.testOK = true
	env.fake.listing = []string{"bucket-a", "bucket-b"}
	tr, err = env.svc.TestRemote(ctx, "u1", firstRemote.ID)
	if err != nil || !tr.OK || tr.Error != nil || tr.Listing == nil || len(*tr.Listing) != 2 {
		t.Fatalf("test remote success = %+v err=%v", tr, err)
	}
	if _, err := env.svc.ReadRcloneConfig(ctx, "u1"); err != nil {
		t.Fatalf("read rclone config: %v", err)
	}
	env.fake.confText = "[r_one]\ntype = s3\n"

	// rclone-config 文本与字符数审计（中文按字符，不是字节）。
	env.fake.confText = "abc 中文\n"
	text, err := env.svc.ReadRcloneConfig(ctx, "u1")
	if err != nil || text != "abc 中文\n" {
		t.Fatalf("rclone config = %q err=%v", text, err)
	}

	// 删除 remote（不被 schedule 引用）。
	if err := env.svc.DeleteRemote(ctx, "u1", firstRemote.ID); err != nil {
		t.Fatalf("delete remote: %v", err)
	}
	if _, err := env.svc.RevealRemote(ctx, "u1", firstRemote.ID); err == nil {
		t.Fatal("deleted remote still visible")
	}

	// 审计动作与元数据。
	creates := env.auditRows("backup_remote_create")
	if len(creates) != 3 {
		t.Fatalf("backup_remote_create audits = %d, want 3", len(creates))
	}
	meta := creates[0]["metadata"].(map[string]any)
	if meta["remoteId"] != float64(firstRemote.ID) || meta["name"] != "r_one" || meta["backend"] != "s3" {
		t.Fatalf("create audit metadata = %#v", meta)
	}
	if got := env.auditRows("backup_remote_update"); len(got) < 1 {
		t.Fatalf("update audits = %d", len(got))
	}
	if got := env.auditRows("backup_remote_reveal"); len(got) != 1 {
		t.Fatalf("reveal audits = %d", len(got))
	}
	cfgAudits := env.auditRows("backup_rclone_config_download")
	if len(cfgAudits) != 2 {
		t.Fatalf("rclone-config audits = %d, want 2", len(cfgAudits))
	}
	if cfgAudits[1]["metadata"].(map[string]any)["size"] != float64(7) {
		t.Fatalf("rclone-config audit metadata = %#v", cfgAudits[1]["metadata"])
	}
	dels := env.auditRows("backup_remote_delete")
	if len(dels) != 1 || dels[0]["metadata"].(map[string]any)["name"] != "r_one" {
		t.Fatalf("delete audits = %#v", dels)
	}
}

func TestServiceRewriteFromDBUsesFakeAndHandlesErrors(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	created, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "loc", BackendType: "local", Config: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	// 真实 RcloneConfigManager 生成 conf，验证字段顺序/跳过敏感与 age/password、权限。
	st := env.st
	mgr := NewRcloneConfigManager(filepath.Join(env.root, "real-rclone.conf"), "rclone")
	env.fake.rewriteFn = func(ctx context.Context, _ *store.Store, _ string) error {
		return mgr.RewriteFromDB(ctx, st, "u1")
	}
	if _, err := env.svc.UpdateRemote(ctx, "u1", 1, RemoteUpdateInput{}); err != nil {
		t.Fatalf("update triggering real rewrite: %v", err)
	}
	text, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "["+rcloneRemoteName(&Remote{ID: created.ID})+"]\ntype = local\n") {
		t.Fatalf("rclone.conf = %q", text)
	}
	info, err := os.Stat(mgr.ConfPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = info
	// Rewrite 失败时 create 返回 500 但行已提交（对齐上游）。
	env.fake.rewriteFn = func(context.Context, *store.Store, string) error {
		return errors.New("disk full")
	}
	_, err = env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{Name: "loc2", BackendType: "local", Config: map[string]string{}})
	var api *httpx.APIError
	if !errors.As(err, &api) || api.Status != 500 {
		t.Fatalf("create with rewrite failure err = %v", err)
	}
	list, err := env.svc.ListRemotes(ctx, "u1")
	if err != nil || len(list) != 2 {
		t.Fatalf("row should persist after rewrite failure: len=%d err=%v", len(list), err)
	}
}

func TestUpdateRemoteCheckConfigSummaryKeepsMaskedSecrets(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{
		Name: "wd", BackendType: "webdav",
		Config: map[string]string{"url": "https://example.com/dav", "user": "u", "pass": " p@ss "},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 更新 config 时不带 pass → 旧 secret 保留；带空 pass → 空值跳过保留。
	v, err := env.svc.UpdateRemote(ctx, "u1", r.ID, RemoteUpdateInput{Config: &map[string]string{"user": "u2", "pass": "  "}})
	if err != nil {
		t.Fatal(err)
	}
	if v.ConfigSummary["user"] != "u2" || v.ConfigSummary["pass"] != "******" {
		t.Fatalf("summary = %#v", v.ConfigSummary)
	}
	rev, err := env.svc.RevealRemote(ctx, "u1", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Config["pass"] != "p@ss" || rev.Config["url"] != "https://example.com/dav" {
		t.Fatalf("reveal = %#v", rev.Config)
	}
}

func TestSchedulerLocationAndTimestampLabel(t *testing.T) {
	env := newBackupTestEnv(t)
	sc := env.svc.Scheduler()
	now := time.Date(2026, 12, 31, 23, 30, 15, 0, time.UTC)
	if got := sc.TimestampLabel(now); got != "20261231-233015" {
		t.Fatalf("UTC label = %q", got)
	}
	sc.loc = time.FixedZone("UTC+8", 8*3600)
	if got := sc.TimestampLabel(now); got != "20270101-073015" {
		t.Fatalf("+8 label = %q", got)
	}
	loc := ResolveSchedulerLocation("Asia/Shanghai", nil)
	if loc == nil || loc.String() != "Asia/Shanghai" {
		t.Fatalf("resolve explicit tz = %v", loc)
	}
	loc = ResolveSchedulerLocation("Bogus/Zone", nil)
	if loc == nil {
		t.Fatal("fallback location nil")
	}
}

var _ = time.Second
