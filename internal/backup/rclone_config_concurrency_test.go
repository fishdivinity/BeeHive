package backup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func obscuredByFakeHelper(plain string) string {
	return base64.StdEncoding.EncodeToString([]byte("obs:" + plain))
}

// RewriteFromDB 在 rclone reveal/obscure 子进程期间不得阻塞 DB（唯一连接）。
func TestRewriteFromDBDoesNotBlockDBWhileRcloneRuns(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "config_helper")
	t.Setenv("FAKE_SLEEP_MS", "200")
	now := "2026-03-04 05:06:07.000000"
	obscuredS3 := obscuredByFakeHelper("real-secret")
	obscuredPass := obscuredByFakeHelper("webpass")
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_remotes(user_id,name,backend_type,encrypted,config_summary,created_at,updated_at) VALUES
		('u1','s3r','s3',0,?,?,?),
		('u1','wd','webdav',0,?,?,?)`,
		`{"provider":"Cloudflare","bucket":"bkt","access_key_id":"AK","endpoint":"https://s3.example.com","region":"auto","secret_access_key":"******","_secrets":{"secret_access_key":"`+obscuredS3+`"}}`, now, now,
		`{"url":"https://dav.example.com","user":"u","pass":"******","_secrets":{"pass":"`+obscuredPass+`"}}`, now, now); err != nil {
		t.Fatal(err)
	}
	mgr := NewRcloneConfigManager(filepath.Join(env.root, "conf", "rclone.conf"), os.Args[0])
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- mgr.RewriteFromDB(ctx, env.st, "u1") }()
	time.Sleep(80 * time.Millisecond) // 让其进入慢 rclone 子进程
	qStart := time.Now()
	for range 5 {
		var count int
		if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_remotes`).Scan(&count); err != nil {
			t.Fatalf("DB query during rewrite: %v", err)
		}
	}
	for range 3 {
		items, err := env.svc.ListRemotes(ctx, "u1")
		if err != nil || len(items) != 2 {
			t.Fatalf("ListRemotes during rewrite = %d err=%v", len(items), err)
		}
	}
	queryElapsed := time.Since(qStart)
	if err := <-done; err != nil {
		t.Fatalf("RewriteFromDB: %v", err)
	}
	total := time.Since(start)
	t.Logf("rewrite total=%v, concurrent DB queries=%v", total, queryElapsed)
	if total < 400*time.Millisecond {
		t.Fatalf("slow rclone fixture did not actually slow rewrite: total=%v", total)
	}
	if queryElapsed > 150*time.Millisecond {
		t.Fatalf("DB queries blocked during rclone subprocess: %v (rewrite total %v)", queryElapsed, total)
	}
	// conf 内容与 DB 修复结果。
	text, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[bh_r1]\ntype = s3\n",
		"secret_access_key = real-secret\n",
		"[bh_r2]\ntype = webdav\n",
		"pass = " + obscuredPass + "\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("conf missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "[bh_r2]") || strings.Contains(text, obscuredS3) {
		t.Fatalf("conf unexpected:\n%s", text)
	}
	var s3Summary, wdSummary string
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT config_summary FROM backup_remotes WHERE name='s3r'`).Scan(&s3Summary); err != nil {
		t.Fatal(err)
	}
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT config_summary FROM backup_remotes WHERE name='wd'`).Scan(&wdSummary); err != nil {
		t.Fatal(err)
	}
	var s3Parsed, wdParsed map[string]any
	if err := json.Unmarshal([]byte(s3Summary), &s3Parsed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wdSummary), &wdParsed); err != nil {
		t.Fatal(err)
	}
	if got := s3Parsed["_secrets"].(map[string]any)["secret_access_key"]; got != "real-secret" {
		t.Fatalf("s3 repaired secret = %v", got)
	}
	if got := wdParsed["_secrets"].(map[string]any)["pass"]; got != "webpass" {
		t.Fatalf("wd repaired secret = %v", got)
	}
}

// rclone 失败时保留原 secret 与 conf 完整。
func TestRewriteFromDBRcloneFailureKeepsSecretsAndWritesCompleteConf(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	now := "2026-03-04 05:06:07.000000"
	obscuredS3 := obscuredByFakeHelper("keep-me")
	original := `{"provider":"Cloudflare","bucket":"bkt","secret_access_key":"******","_secrets":{"secret_access_key":"` + obscuredS3 + `"}}`
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_remotes(user_id,name,backend_type,encrypted,config_summary,created_at,updated_at)
		VALUES ('u1','s3r','s3',0,?,?,?)`, original, now, now); err != nil {
		t.Fatal(err)
	}
	mgr := NewRcloneConfigManager(filepath.Join(env.root, "missing-rclone.conf"), filepath.Join(env.root, "no-such-rclone-binary"))
	if err := mgr.RewriteFromDB(ctx, env.st, "u1"); err != nil {
		t.Fatalf("rewrite with missing rclone: %v", err)
	}
	text, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "[bh_r1]\ntype = s3\n") || !strings.Contains(text, "secret_access_key = "+obscuredS3+"\n") {
		t.Fatalf("conf not complete on rclone failure:\n%s", text)
	}
	var stored string
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT config_summary FROM backup_remotes WHERE name='s3r'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != original {
		t.Fatalf("DB summary changed on rclone failure:\n got=%s\nwant=%s", stored, original)
	}
}

// 多个 Manager 实例并发 RewriteFromDB + ReadText 同一 ConfPath：
// 全部成功、读到完整旧/新版本、最终为最新 DB、目录无残留 .rclone-*.tmp。
func TestRcloneConfigConcurrentRewriteAndRead(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "config_helper")
	t.Setenv("FAKE_SLEEP_MS", "5")
	if _, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{
		Name: "wd", BackendType: "webdav",
		Config: map[string]string{"url": "https://dav.example.com", "user": "u", "pass": "slowpass"},
	}); err != nil {
		t.Fatal(err)
	}
	// 用独立临时 conf 计算预期完整内容。
	expectedA, err := func() (string, error) {
		m := NewRcloneConfigManager(filepath.Join(env.root, "expectedA.conf"), os.Args[0])
		if err := m.RewriteFromDB(ctx, env.st, "u1"); err != nil {
			return "", err
		}
		return m.ReadText()
	}()
	if err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(env.root, "shared", "rclone.conf")
	mgr1 := NewRcloneConfigManager(confPath, os.Args[0])
	mgr2 := NewRcloneConfigManager(confPath, os.Args[0])
	confDir := filepath.Dir(confPath)

	runWave := func(allowed ...string) string {
		t.Helper()
		readerStop := make(chan struct{})
		readerErrs := make(chan string, 32)
		var rwg sync.WaitGroup
		for range 8 {
			rwg.Go(func() {
				for {
					select {
					case <-readerStop:
						return
					default:
					}
					text, err := mgr1.ReadText()
					if err != nil {
						select {
						case readerErrs <- fmt.Sprintf("ReadText error: %v", err):
						default:
						}
						return
					}
					if text != "" {
						matched := false
						for _, a := range allowed {
							if a != "" && text == a {
								matched = true
								break
							}
						}
						if !matched {
							select {
							case readerErrs <- fmt.Sprintf("partial/unknown conf content len=%d", len(text)):
							default:
							}
							return
						}
					}
					runtime.Gosched()
				}
			})
		}
		var wwg sync.WaitGroup
		writerErrs := make(chan error, 32)
		for g := range 16 {
			wwg.Add(1)
			go func(g int) {
				defer wwg.Done()
				for i := range 1 {
					m := mgr1
					if (g+i)%2 == 1 {
						m = mgr2
					}
					if err := m.RewriteFromDB(ctx, env.st, "u1"); err != nil {
						writerErrs <- err
						return
					}
				}
			}(g)
		}
		wwg.Wait()
		close(readerStop)
		rwg.Wait()
		close(writerErrs)
		close(readerErrs)
		for err := range writerErrs {
			t.Fatalf("concurrent RewriteFromDB: %v", err)
		}
		for msg := range readerErrs {
			t.Fatalf("concurrent ReadText saw %s", msg)
		}
		final, err := mgr1.ReadText()
		if err != nil {
			t.Fatal(err)
		}
		return final
	}
	finalA := runWave(expectedA)
	if finalA != expectedA {
		t.Fatalf("wave1 final conf mismatch:\ngot:\n%s\nwant:\n%s", finalA, expectedA)
	}
	if entries, err := os.ReadDir(confDir); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".rclone-") || strings.HasSuffix(e.Name(), ".tmp") {
				t.Fatalf("leftover temp file in conf dir: %s", e.Name())
			}
		}
	}
	// 第二波：更新 DB 状态（新增 remote），读者只允许看到完整 A/B 版本。
	if _, err := env.svc.CreateRemote(ctx, "u1", RemoteCreateInput{
		Name: "wd2", BackendType: "webdav",
		Config: map[string]string{"url": "https://dav2.example.com", "user": "u2", "pass": "second-pass"},
	}); err != nil {
		t.Fatal(err)
	}
	expectedB, err := func() (string, error) {
		m := NewRcloneConfigManager(filepath.Join(env.root, "expectedB.conf"), os.Args[0])
		if err := m.RewriteFromDB(ctx, env.st, "u1"); err != nil {
			return "", err
		}
		return m.ReadText()
	}()
	if err != nil {
		t.Fatal(err)
	}
	if expectedB == expectedA || !strings.Contains(expectedB, "[bh_r2]") {
		t.Fatalf("expectedB not new state:\n%s", expectedB)
	}
	finalB := runWave(expectedA, expectedB)
	if finalB != expectedB {
		t.Fatalf("wave2 final conf mismatch:\ngot:\n%s\nwant:\n%s", finalB, expectedB)
	}
}

func TestRcloneConfigKeepsOtherUsersAndNamespacesSections(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	env.seedUser("u2", "u2@example.com")
	now := "2026-03-04 05:06:07.000000"
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_remotes(user_id,name,backend_type,encrypted,config_summary,created_at,updated_at) VALUES
		('u1','same','s3',0,?,?,?),
		('u2','same','s3',0,?,?,?)`,
		`{"provider":"Cloudflare","bucket":"one","_secrets":{"secret_access_key":"secret-one"}}`, now, now,
		`{"provider":"Cloudflare","bucket":"two","_secrets":{"secret_access_key":"secret-two"}}`, now, now); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(env.root, "shared", "rclone.conf")
	mgr := NewRcloneConfigManager(confPath, filepath.Join(env.root, "missing-rclone"))
	// 以 u1 身份重写也不能丢掉 u2 的 remote；两个同名 remote 使用各自的隔离段名。
	if err := mgr.RewriteFromDB(ctx, env.st, "u1"); err != nil {
		t.Fatalf("rewrite for u1: %v", err)
	}
	text, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[bh_r1]\ntype = s3\n", "[bh_r2]\ntype = s3\n", "secret_access_key = secret-one\n", "secret_access_key = secret-two\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("shared conf missing %q:\n%s", want, text)
		}
	}
	var id1, id2 int64
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT id FROM backup_remotes WHERE user_id='u1'`).Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT id FROM backup_remotes WHERE user_id='u2'`).Scan(&id2); err != nil {
		t.Fatal(err)
	}
	if got := RemoteRoot(&Remote{ID: id1, Name: "same", ConfigSummary: `{"bucket":"one"}`}); got != fmt.Sprintf("bh_r%d:one/", id1) {
		t.Fatalf("u1 RemoteRoot = %q", got)
	}
	if got := RemoteRoot(&Remote{ID: id2, Name: "same", ConfigSummary: `{"bucket":"two"}`}); got != fmt.Sprintf("bh_r%d:two/", id2) {
		t.Fatalf("u2 RemoteRoot = %q", got)
	}
	// 两人并发重写后仍同时存在。
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, uid := range []string{"u1", "u2"} {
		wg.Go(func() { errs <- mgr.RewriteFromDB(ctx, env.st, uid) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent rewrite: %v", err)
		}
	}
	final, err := mgr.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(final, "[bh_r1]") || !strings.Contains(final, "[bh_r2]") {
		t.Fatalf("concurrent rewrites lost a user's remote:\n%s", final)
	}
}
