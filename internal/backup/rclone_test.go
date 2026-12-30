package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("BEHIVE_FAKE_RCLONE_MODE"); mode != "" {
		os.Exit(fakeRcloneProcess(mode))
	}
	os.Exit(m.Run())
}

func fakeRcloneProcess(mode string) int {
	args := os.Args[1:]
	switch mode {
	case "config_helper":
		if ms, _ := strconv.Atoi(os.Getenv("FAKE_SLEEP_MS")); ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
		for i, a := range args {
			if a == "obscure" && i+1 < len(args) {
				fmt.Print(base64.StdEncoding.EncodeToString([]byte("obs:" + args[i+1])))
				return 0
			}
			if a == "reveal" && i+1 < len(args) {
				raw, err := base64.StdEncoding.DecodeString(args[i+1])
				if err != nil || !strings.HasPrefix(string(raw), "obs:") {
					return 1
				}
				fmt.Print(strings.TrimPrefix(string(raw), "obs:"))
				return 0
			}
		}
		return 1
	case "lsd_ok":
		fmt.Println("          -1 2026-01-01 00:00:00        -1 bucket-one")
		fmt.Println("          -1 2026-01-01 00:00:00        -1 bucket two")
		return 0
	case "lsd_fail":
		fmt.Fprintln(os.Stderr, "2026/01/01 ERROR SignatureDoesNotMatch: bad signature")
		return 1
	case "copyto":
		if os.Getenv("FAKE_BIG_STDERR") == "1" {
			filler := strings.Repeat("L", 4096)
			for range 300 {
				fmt.Fprintln(os.Stderr, filler)
			}
			fmt.Fprintln(os.Stderr, `{"stats":{"bytes":777,"totalBytes":888,"speed":9.5,"eta":1}}`)
			fmt.Fprintln(os.Stderr, "TAIL-MARKER")
		}
		if line := os.Getenv("FAKE_STDERR"); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
		if line := os.Getenv("FAKE_STDOUT"); line != "" {
			_, _ = fmt.Fprintln(os.Stdout, line)
		}
		if timeout := os.Getenv("FAKE_SLEEP_MS"); timeout != "" {
			ms, _ := strconv.Atoi(timeout)
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
		rc, _ := strconv.Atoi(os.Getenv("FAKE_EXIT"))
		return rc
	case "lsjson":
		if msg := os.Getenv("FAKE_STDERR"); msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
		fmt.Print(os.Getenv("FAKE_STDOUT"))
		rc, _ := strconv.Atoi(os.Getenv("FAKE_EXIT"))
		return rc
	default:
		return 2
	}
}

func TestRcloneRunnerRunProgressExitAndTimeout(t *testing.T) {
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "copyto")
	stderrLine := `{"stats":{"bytes":100,"totalBytes":200,"speed":42.5,"eta":3}}`
	t.Setenv("FAKE_STDERR", stderrLine)
	t.Setenv("FAKE_STDOUT", "hello stdout")
	t.Setenv("FAKE_EXIT", "3")
	runner := NewRcloneRunner(os.Args[0], "/tmp/conf")
	prog := make([]Progress, 0)
	rc, logText, err := runner.Run(context.Background(), []string{"copyto", "a", "b"}, func(p Progress) { prog = append(prog, p) }, 0)
	if err != nil || rc != 3 {
		t.Fatalf("run rc=%d err=%v log=%q", rc, err, logText)
	}
	if len(prog) != 1 || prog[0].BytesTransferred != 100 || prog[0].BytesTotal != 200 || prog[0].Speed != 42.5 || prog[0].ETASeconds == nil || *prog[0].ETASeconds != 3 {
		t.Fatalf("progress = %+v", prog)
	}
	if !strings.Contains(logText, "hello stdout") || !strings.Contains(logText, stderrLine) {
		t.Fatalf("captured log = %q", logText)
	}
	// 日志采集上限。
	t.Setenv("FAKE_STDOUT", strings.Repeat("x", 400)+"\n")
	runner.LogCaptureMaxBytes = 64
	_, logText, err = runner.Run(context.Background(), []string{"copyto", "a", "b"}, nil, 0)
	if err != nil || len(logText) > 64 {
		t.Fatalf("bounded capture len=%d err=%v", len(logText), err)
	}
	// 超时 → ErrRcloneTimeout。
	t.Setenv("FAKE_SLEEP_MS", "5000")
	start := time.Now()
	_, _, err = runner.Run(context.Background(), []string{"copyto", "a", "b"}, nil, 100*time.Millisecond)
	if !errors.Is(err, ErrRcloneTimeout) {
		t.Fatalf("timeout err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestRcloneRunnerLsJSON(t *testing.T) {
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "lsjson")
	t.Setenv("FAKE_STDOUT", `[{"Name":"a.tar.gz","IsDir":false}]`)
	t.Setenv("FAKE_EXIT", "0")
	runner := NewRcloneRunner(os.Args[0], "/tmp/conf")
	items, err := runner.LsJSON(context.Background(), "r:", 1)
	if err != nil || len(items) != 1 || items[0]["Name"] != "a.tar.gz" {
		t.Fatalf("lsjson = %v err=%v", items, err)
	}
	t.Setenv("FAKE_STDOUT", `not json`)
	if _, err := runner.LsJSON(context.Background(), "r:", 1); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("invalid lsjson err = %v", err)
	}
	t.Setenv("FAKE_EXIT", "1")
	t.Setenv("FAKE_STDERR", "remote not found")
	if _, err := runner.LsJSON(context.Background(), "r:", 1); err == nil || !strings.Contains(err.Error(), "remote not found") {
		t.Fatalf("failed lsjson err = %v", err)
	}
	t.Setenv("FAKE_EXIT", "0")
	t.Setenv("FAKE_STDOUT", "")
	items, err = runner.LsJSON(context.Background(), "r:", 1)
	if err != nil || items == nil || len(items) != 0 {
		t.Fatalf("empty lsjson = %#v err=%v", items, err)
	}
}

func TestRcloneConfigManagerRewriteAndTestPath(t *testing.T) {
	env := newBackupTestEnv(t)
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "config_helper")
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	// 初始：s3 secret 是历史 obscured 值；webdav pass 明文。
	obscured, err := NewRcloneConfigManager(filepath.Join(env.root, "x"), os.Args[0]).ObscurePassword("real-secret")
	if err != nil {
		t.Fatalf("obscure: %v", err)
	}
	now := "2026-03-04 05:06:07.000000"
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_remotes(user_id,name,backend_type,encrypted,config_summary,created_at,updated_at) VALUES
		('u1','s3r','s3',0,?,?,?),
		('u1','wd','webdav',0,?,?,?),
		('u1','cryptage','local',1,?,?,?)`,
		`{"provider":"Cloudflare","bucket":"bkt","access_key_id":" AK ","endpoint":"https://s3.example.com","region":"auto","secret_access_key":"******","_secrets":{"secret_access_key":"`+obscured+`","age_passphrase":"age-secret","password":"skip-me"}}`, now, now,
		`{"url":" https://dav.example.com ","user":"user","pass":"******","_secrets":{"pass":"webpass"}}`, now, now,
		`{"_secrets":{"age_passphrase":"only-age"}}`, now, now); err != nil {
		t.Fatal(err)
	}
	mgr := NewRcloneConfigManager(filepath.Join(env.root, "conf", "rclone.conf"), os.Args[0])
	if err := mgr.RewriteFromDB(ctx, env.st, "u1"); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	text, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[bh_r1]\ntype = s3\n",
		"access_key_id = AK\n",
		"endpoint = https://s3.example.com\n",
		"region = auto\n",
		"secret_access_key = real-secret\n",
		"[bh_r2]\ntype = webdav\n",
		"url = https://dav.example.com\n",
		"user = user\n",
		"pass = " + base64.StdEncoding.EncodeToString([]byte("obs:webpass")) + "\n",
		"[bh_r3]\ntype = local\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rclone.conf missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"bucket =", "age-secret", "only-age", "skip-me", "password =", agePassphraseKey()} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("rclone.conf unexpectedly contains %q:\n%s", forbidden, text)
		}
	}
	// DB 里历史 obscured s3 secret 已修复为明文，其余 secrets 保留。
	var fixed string
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT config_summary FROM backup_remotes WHERE name='s3r'`).Scan(&fixed); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(fixed), &parsed); err != nil {
		t.Fatal(err)
	}
	sec := parsed["_secrets"].(map[string]any)
	if sec["secret_access_key"] != "real-secret" || sec["age_passphrase"] != "age-secret" || sec["password"] != "skip-me" {
		t.Fatalf("repaired secrets = %#v", sec)
	}
	// 再次 rewrite（幂等：明文不再被当 obscured）。
	if err := mgr.RewriteFromDB(ctx, env.st, "u1"); err != nil {
		t.Fatal(err)
	}
	text2, _ := mgr.ReadText()
	if text2 != text {
		// 明文 secret 可能会被 helper reveal 解码失败保持原文；webdav obscure 输出稳定。
		t.Fatalf("second rewrite differs:\nfirst:\n%s\nsecond:\n%s", text, text2)
	}

	// TestPath 成功：lsd 输出切分（第 5 段保留剩余词）与上限 50。
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "lsd_ok")
	ok, testErr, listing := mgr.TestPath("bh_r1:bkt")
	if !ok || testErr != nil || len(listing) != 2 || listing[0] != "bucket-one" || listing[1] != "bucket two" {
		t.Fatalf("testpath ok = %v %v %v", ok, testErr, listing)
	}
	// TestPath 失败：stderr 末尾 1500 字符。
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "lsd_fail")
	ok, testErr, listing = mgr.TestPath("bh_r1:bkt")
	if ok || testErr == nil || listing != nil || !strings.Contains(*testErr, "SignatureDoesNotMatch") {
		t.Fatalf("testpath fail = %v %v %v", ok, testErr, listing)
	}
}

func agePassphraseKey() string { return "age_passphrase =" }

func TestConfigSplitSanitizeAndEndpointNormalization(t *testing.T) {
	in := map[string]string{
		"provider": "Cloudflare", "bucket": " bkt ", "endpoint": " https://acc.r2.cloudflarestorage.com/bkt/ ",
		"secret_access_key": " sk ", "access_key_id": " ak ", "unknown": "x",
	}
	non, sec := SplitConfig("s3", in)
	if non["provider"] != "Cloudflare" || non["bucket"] != "bkt" || non["endpoint"] != "https://acc.r2.cloudflarestorage.com" ||
		non["access_key_id"] != "ak" || non["region"] != "auto" {
		t.Fatalf("split non-sensitive = %#v", non)
	}
	if sec["secret_access_key"] != "sk" || len(sec) != 1 {
		t.Fatalf("split sensitive = %#v", sec)
	}
	summary := SanitizeConfigSummary("s3", in)
	if summary["secret_access_key"] != "******" || summary["endpoint"] != in["endpoint"] || summary["bucket"] != in["bucket"] {
		t.Fatalf("sanitize summary = %#v", summary)
	}
	if _, exists := summary["unknown"]; exists {
		t.Fatal("unknown key leaked into summary")
	}
	if NormalizeS3Endpoint("https://host/") != "https://host" || NormalizeS3Endpoint("https://host/b/k/") != "https://host" ||
		NormalizeS3Endpoint("http://host") != "http://host" || NormalizeS3Endpoint("host/path") != "host/path" {
		t.Fatal("endpoint normalization mismatch")
	}
	if got := RemotePath(&Remote{Name: "r", ConfigSummary: `{"bucket":"bkt"}`}, "f.tar.gz"); got != "r:bkt/f.tar.gz" {
		t.Fatalf("RemotePath = %q", got)
	}
	if got := RemotePath(&Remote{Name: "r", ConfigSummary: `{}`}, "f.tar.gz"); got != "r:f.tar.gz" {
		t.Fatalf("RemotePath no bucket = %q", got)
	}
	if got := RemoteRoot(&Remote{Name: "r", ConfigSummary: `{"bucket":"bkt"}`}); got != "r:bkt/" {
		t.Fatalf("RemoteRoot = %q", got)
	}
	if got := RemoteRoot(&Remote{Name: "r", ConfigSummary: `{}`}); got != "r:" {
		t.Fatalf("RemoteRoot no bucket = %q", got)
	}
	// 无白名单的 crypt：全部忽略。
	non, sec = SplitConfig("crypt", map[string]string{"remote": "base:path", "pass": "x"})
	if len(non) != 0 || len(sec) != 0 {
		t.Fatalf("crypt split = %v %v", non, sec)
	}
}

func TestVacuumIntoExcludesDataKeepsSchemaAndEscapesPath(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES ('u1','a','{}','t')`); err != nil {
		t.Fatal(err)
	}
	// 路径含单引号也必须可用。
	dir := filepath.Join(env.root, "it's a snapshot")
	target := filepath.Join(dir, "db.sqlite3")
	if err := VacuumInto(ctx, env.st, target); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}
	db, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_logs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("audit_logs in copy = %d err=%v", count, err)
	}
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("users in copy = %d err=%v", count, err)
	}
	var name string
	if err := db.QueryRowContext(context.Background(), `SELECT name FROM sqlite_master WHERE type='table' AND name='ws_relay_frames'`).Scan(&name); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("absent excluded table lookup err = %v", err)
	}
	// target 目录为文件 → 报错（快照失败可被 runner 捕获）。
	badTarget := filepath.Join(env.root, "plainfile", "db.sqlite3")
	if err := os.WriteFile(filepath.Join(env.root, "plainfile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VacuumInto(ctx, env.st, badTarget); err == nil {
		t.Fatal("vacuum into under file parent should fail")
	}
}

func TestExtractZipRejectsPathTraversalAndWrongPassword(t *testing.T) {
	env := newBackupTestEnv(t)
	src := filepath.Join(env.root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(env.root, "a.zip")
	if _, err := BuildEncryptedZip(src, zipPath, "pw"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(env.root, "out")
	if err := ExtractZip(zipPath, out, "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if err := ExtractZip(zipPath, out, "pw"); err != nil {
		t.Fatalf("extract: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(out, "a.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("extracted = %q err=%v", got, err)
	}
	// tar.gz 路径安全：注入 ../evil 的 tar 头必须被拒绝。
	tarPath := filepath.Join(env.root, "evil.tar.gz")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("bad")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ExtractTarGz(tarPath, out); err == nil {
		t.Fatal("tar traversal accepted")
	}
}
