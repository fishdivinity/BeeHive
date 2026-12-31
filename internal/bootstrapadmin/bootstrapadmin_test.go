package bootstrapadmin

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

var fixedNow = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func openBootstrapStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "beehive.db"))
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	return st
}

func envFrom(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func optsFor(t *testing.T, values map[string]string, dataDir string) Options {
	t.Helper()
	return Options{
		Now:     func() time.Time { return fixedNow },
		Getenv:  envFrom(values),
		DataDir: dataDir,
	}
}

func TestEnsureAdminCreatesFromEnvAndHashesPassword(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	const password = "Str0ngPass!23"
	dataDir := t.TempDir()
	res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
		EnvEmail:    "  Admin@Example.COM  ",
		EnvPassword: password,
	}, dataDir))
	if err != nil {
		t.Fatalf("EnsureAdmin：%v", err)
	}
	if !res.Created || res.Status != StatusCreatedFromEnv || res.Source != "env" ||
		res.Email != "admin@example.com" || res.PasswordFile != "" || res.GeneratedPassword != "" || !res.EnvConfigured {
		t.Fatalf("结果不对：%+v", res)
	}
	user, err := st.UserByEmail(ctx, "admin@example.com")
	if err != nil || user == nil {
		t.Fatalf("读管理员：%v %v", user, err)
	}
	if !user.IsAdmin || !user.IsEnabled || user.Email != "admin@example.com" {
		t.Fatalf("管理员字段不对：%+v", user)
	}
	if !user.CreatedAt.Equal(fixedNow) {
		t.Fatalf("created_at = %s want %s", user.CreatedAt, fixedNow)
	}
	if user.PasswordHash == password || strings.Contains(user.PasswordHash, password) {
		t.Fatal("密码哈希不能包含明文密码")
	}
	if !strings.HasPrefix(user.PasswordHash, "$pbkdf2-sha256$") {
		t.Fatalf("哈希格式不对：%q", user.PasswordHash)
	}
	ok, err := security.VerifyPassword(password, user.PasswordHash)
	if err != nil || !ok {
		t.Fatalf("密码校验失败：ok=%v err=%v", ok, err)
	}
	// 环境变量方式不落盘初始密码文件。
	if _, err := os.Stat(filepath.Join(dataDir, PasswordFileName)); err == nil {
		t.Fatal("env 方式不应创建初始密码文件")
	}
}

func TestEnsureAdminIdempotentAndIgnoresEnvWhenUsersExist(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	dir := t.TempDir()
	first, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
		EnvEmail:    "first@example.com",
		EnvPassword: "first-password",
	}, dir))
	if err != nil || !first.Created {
		t.Fatalf("首次创建：%+v %v", first, err)
	}
	second, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
		EnvEmail:    "second@example.com",
		EnvPassword: "second-password",
	}, dir))
	if err != nil {
		t.Fatalf("二次启动：%v", err)
	}
	if second.Created || second.Status != StatusSkippedExisting || !second.EnvConfigured {
		t.Fatalf("二次启动结果：%+v", second)
	}
	firstUser, _ := st.UserByEmail(ctx, "first@example.com")
	secondUser, _ := st.UserByEmail(ctx, "second@example.com")
	if firstUser == nil || secondUser != nil {
		t.Fatalf("用户被改动：first=%v second=%v", firstUser, secondUser)
	}
	if ok, _ := security.VerifyPassword("first-password", firstUser.PasswordHash); !ok {
		t.Fatal("原管理员密码被覆盖")
	}
	if ok, _ := security.VerifyPassword("second-password", firstUser.PasswordHash); ok {
		t.Fatal("新 env 密码不应生效")
	}
}

func TestEnsureAdminSkipsWhenOnlyNormalUserExists(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	hash, err := security.HashPassword("normal-password")
	if err != nil {
		t.Fatal(err)
	}
	err = st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertUserTx(ctx, tx, &store.User{
			ID: "normal-user-id", Email: "normal@example.com", PasswordHash: hash,
			IsAdmin: false, IsEnabled: true, CreatedAt: fixedNow,
		})
	})
	if err != nil {
		t.Fatalf("插入普通用户：%v", err)
	}
	res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
		EnvEmail:    "admin@example.com",
		EnvPassword: "admin-password",
	}, t.TempDir()))
	if err != nil {
		t.Fatalf("EnsureAdmin：%v", err)
	}
	if res.Created || res.Status != StatusSkippedExisting {
		t.Fatalf("已有普通用户时应跳过：%+v", res)
	}
	admin, _ := st.UserByEmail(ctx, "admin@example.com")
	if admin != nil {
		t.Fatal("不应把 env 管理员追加到已有普通用户的库")
	}
	normal, _ := st.UserByEmail(ctx, "normal@example.com")
	if normal == nil || normal.IsAdmin {
		t.Fatalf("普通用户被改动：%+v", normal)
	}
}

func TestEnsureAdminRejectsInvalidOrPartialEnvWithoutCreating(t *testing.T) {
	cases := []struct {
		name     string
		email    string
		password string
	}{
		{"缺邮箱", "", "valid-password"},
		{"缺密码", "admin@example.com", ""},
		{"邮箱仅空白", "   ", "valid-password"},
		{"邮箱无at", "admin.example.com", "valid-password"},
		{"邮箱域名无点", "admin@example", "valid-password"},
		{"短密码5", "admin@example.com", "12345"},
		{"短密码按字符计数", "admin@example.com", "密码密码密"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openBootstrapStore(t)
			dir := t.TempDir()
			res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
				EnvEmail:    tc.email,
				EnvPassword: tc.password,
			}, dir))
			if err == nil {
				t.Fatalf("应拒绝：%+v", res)
			}
			if res.Created || res.Status != StatusInvalidEnv || !res.EnvConfigured {
				t.Fatalf("结果不对：%+v", res)
			}
			if tc.password != "" && len([]byte(tc.password)) >= 6 && strings.Contains(err.Error(), tc.password) {
				t.Fatalf("错误信息泄露了密码：%v", err)
			}
			any, checkErr := st.HasAnyUser(ctx)
			if checkErr != nil || any {
				t.Fatalf("不应创建用户：any=%v err=%v", any, checkErr)
			}
			if _, statErr := os.Stat(filepath.Join(dir, PasswordFileName)); statErr == nil {
				t.Fatal("非法 env 不应生成密码文件")
			}
		})
	}
	// 密码按 Unicode 字符计数：6 个汉字等价于注册接口的 min_length=6。
	ctx := context.Background()
	st := openBootstrapStore(t)
	res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{
		EnvEmail:    "unicode@example.com",
		EnvPassword: "密码密码密码",
	}, t.TempDir()))
	if err != nil || !res.Created {
		t.Fatalf("6 个字符的密码应接受：%+v %v", res, err)
	}
	user, err := st.UserByEmail(ctx, "unicode@example.com")
	if err != nil || user == nil {
		t.Fatalf("读用户：%v %v", user, err)
	}
	if utf8.RuneCountInString("密码密码密码") != 6 {
		t.Fatal("测试前提错误")
	}
	if ok, _ := security.VerifyPassword("密码密码密码", user.PasswordHash); !ok {
		t.Fatal("Unicode 密码应可校验")
	}
}

func TestEnsureAdminAutoGeneratesStrongPasswordAndPersistsFile(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	dir := t.TempDir()
	res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{}, dir))
	if err != nil {
		t.Fatalf("EnsureAdmin：%v", err)
	}
	if !res.Created || res.Status != StatusCreatedGenerated || res.Source != "auto-generated" ||
		res.Email != DefaultEmail || res.EnvConfigured {
		t.Fatalf("结果不对：%+v", res)
	}
	if res.PasswordFile != filepath.Join(dir, PasswordFileName) {
		t.Fatalf("密码文件路径 = %q", res.PasswordFile)
	}
	raw, err := os.ReadFile(res.PasswordFile)
	if err != nil {
		t.Fatalf("读密码文件：%v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "email: "+DefaultEmail {
		t.Fatalf("密码文件格式不对：%q", raw)
	}
	if !strings.HasPrefix(lines[1], "password: ") {
		t.Fatalf("密码文件格式不对：%q", raw)
	}
	password := strings.TrimPrefix(lines[1], "password: ")
	if res.GeneratedPassword != password {
		t.Fatal("返回的自动生成密码应与落盘凭证一致")
	}
	if utf8.RuneCountInString(password) != GeneratedPasswordLength {
		t.Fatalf("随机密码长度 = %d want %d", utf8.RuneCountInString(password), GeneratedPasswordLength)
	}
	for _, ch := range password {
		if !strings.ContainsRune(passwordAlphabet, ch) {
			t.Fatalf("随机密码字符 %q 不在字母表内", ch)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(res.PasswordFile)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("密码文件权限 = %o want 600", perm)
		}
	}
	user, err := st.UserByEmail(ctx, DefaultEmail)
	if err != nil || user == nil || !user.IsAdmin || !user.IsEnabled {
		t.Fatalf("自动创建的管理员：%+v %v", user, err)
	}
	if ok, err := security.VerifyPassword(password, user.PasswordHash); err != nil || !ok {
		t.Fatalf("生成密码应可校验：ok=%v err=%v", ok, err)
	}
}

func TestEnsureAdminAutoGenerateDoesNotRewriteFileOnRestart(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	dir := t.TempDir()
	first, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{}, dir))
	if err != nil || !first.Created {
		t.Fatalf("首次自动创建：%+v %v", first, err)
	}
	original, err := os.ReadFile(first.PasswordFile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{}, dir))
	if err != nil || second.Created || second.Status != StatusSkippedExisting || second.PasswordFile != "" || second.GeneratedPassword != "" {
		t.Fatalf("重启应跳过且不返回密码文件：%+v %v", second, err)
	}
	after, err := os.ReadFile(first.PasswordFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatal("重启不应重写初始密码文件")
	}
	user, _ := st.UserByEmail(ctx, DefaultEmail)
	if user == nil || len(string(after)) == 0 {
		t.Fatal("管理员或凭证文件丢失")
	}
}

func TestEnsureAdminAutoGenerateFileFailureDoesNotCreateUnreachableAdmin(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	base := t.TempDir()
	blocker := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := EnsureAdmin(ctx, st, optsFor(t, map[string]string{}, filepath.Join(blocker, "data")))
	if err == nil {
		t.Fatalf("凭证无法落盘时应失败：%+v", res)
	}
	if res.Created || res.Status != StatusFailed || res.PasswordFile != "" {
		t.Fatalf("结果不对：%+v", res)
	}
	any, checkErr := st.HasAnyUser(ctx)
	if checkErr != nil || any {
		t.Fatalf("不应留下无凭证的管理员：any=%v err=%v", any, checkErr)
	}
}

func TestEnsureAdminConcurrentCreatesExactlyOne(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	dir := t.TempDir()
	const workers = 8
	var wg sync.WaitGroup
	results := make([]Result, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = EnsureAdmin(ctx, st, Options{
				Now:     func() time.Time { return fixedNow },
				Getenv:  envFrom(map[string]string{}),
				DataDir: dir,
			})
		}(i)
	}
	wg.Wait()
	created := 0
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d：%v", i, errs[i])
		}
		if results[i].Created {
			created++
			if results[i].Status != StatusCreatedGenerated || results[i].PasswordFile == "" || results[i].GeneratedPassword == "" {
				t.Fatalf("worker %d 创建结果：%+v", i, results[i])
			}
		} else if results[i].Status != StatusSkippedExisting {
			t.Fatalf("worker %d 非预期结果：%+v", i, results[i])
		}
	}
	if created != 1 {
		t.Fatalf("并发创建成功次数 = %d want 1", created)
	}
	user, err := st.UserByEmail(ctx, DefaultEmail)
	if err != nil || user == nil || !user.IsAdmin {
		t.Fatalf("读唯一管理员：%+v %v", user, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, PasswordFileName))
	if err != nil {
		t.Fatal(err)
	}
	_, password, ok := strings.Cut(string(raw), "password: ")
	if !ok {
		t.Fatalf("凭证文件：%q", raw)
	}
	password = strings.TrimSpace(password)
	if verified, err := security.VerifyPassword(password, user.PasswordHash); err != nil || !verified {
		t.Fatalf("落盘密码应与唯一管理员匹配：ok=%v err=%v", verified, err)
	}
}

func TestEnsureAdminReadsProcessEnvByDefault(t *testing.T) {
	t.Setenv(EnvEmail, "env-admin@example.com")
	t.Setenv(EnvPassword, "env-password")
	ctx := context.Background()
	st := openBootstrapStore(t)
	res, err := EnsureAdmin(ctx, st, Options{DataDir: t.TempDir()})
	if err != nil || !res.Created || res.Email != "env-admin@example.com" {
		t.Fatalf("默认读取进程 env：%+v %v", res, err)
	}
	user, _ := st.UserByEmail(ctx, "env-admin@example.com")
	if user == nil || !user.IsAdmin {
		t.Fatal("进程 env 未创建管理员")
	}
}
