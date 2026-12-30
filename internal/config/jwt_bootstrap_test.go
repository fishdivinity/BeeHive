package config

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestEnsureJWTSecretLoadsPersistedFileAndIgnoresEnvironment(t *testing.T) {
	dir := t.TempDir()
	want := strings.Repeat("b", 48)
	path := filepath.Join(dir, jwtSecretFileName)
	if err := os.WriteFile(path, []byte(jwtSecretFileHead+want+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{JWTSecret: strings.Repeat("c", 40)}
	changed, err := EnsureJWTSecret(cfg, dir)
	if err != nil || changed {
		t.Fatalf("EnsureJWTSecret() = %v, %v; want false, nil", changed, err)
	}
	if cfg.JWTSecret != want {
		t.Fatalf("JWTSecret = %q, want persisted file value", cfg.JWTSecret)
	}
}

func TestEnsureJWTSecretImportsStrongEnvironmentOnce(t *testing.T) {
	dir := t.TempDir()
	want := strings.Repeat("a", 40)
	cfg := &Config{JWTSecret: want}
	changed, err := EnsureJWTSecret(cfg, dir)
	if err != nil || !changed {
		t.Fatalf("EnsureJWTSecret() = %v, %v; want true, nil", changed, err)
	}
	if cfg.JWTSecret != want {
		t.Fatalf("JWTSecret = %q, want migrated environment value", cfg.JWTSecret)
	}
	path := filepath.Join(dir, jwtSecretFileName)
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), want) {
		t.Fatalf("旧环境值未写入密钥文件：err=%v", err)
	}
	if !strings.Contains(string(data), "DO NOT EDIT") {
		t.Fatalf("密钥文件缺少禁止手改说明")
	}
	// 文件一旦存在就是权威来源，后续环境值不再覆盖。
	cfg = &Config{JWTSecret: strings.Repeat("d", 40)}
	changed, err = EnsureJWTSecret(cfg, dir)
	if err != nil || changed {
		t.Fatalf("第二次 EnsureJWTSecret() = %v, %v; want false, nil", changed, err)
	}
	if cfg.JWTSecret != want {
		t.Fatalf("已存在文件被环境变量覆盖：%q", cfg.JWTSecret)
	}
}

func TestEnsureJWTSecretGeneratesAndReusesPersistedValue(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{}
	changed, err := EnsureJWTSecret(cfg, dir)
	if err != nil || !changed {
		t.Fatalf("EnsureJWTSecret() = %v, %v; want true, nil", changed, err)
	}
	if len(cfg.JWTSecret) != 64 {
		t.Fatalf("生成的密钥长度 = %d, want 64", len(cfg.JWTSecret))
	}
	if _, err := hex.DecodeString(cfg.JWTSecret); err != nil {
		t.Fatalf("生成的密钥不是十六进制：%v", err)
	}
	path := filepath.Join(dir, jwtSecretFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), cfg.JWTSecret) {
		t.Fatalf("持久化文件未包含生成的密钥")
	}
	if !strings.Contains(string(data), "DO NOT EDIT") {
		t.Fatalf("密钥文件缺少禁止手改说明")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("密钥文件权限 = %o, want 600", mode)
		}
	}

	first := cfg.JWTSecret
	cfg = &Config{}
	changed, err = EnsureJWTSecret(cfg, dir)
	if err != nil || changed {
		t.Fatalf("第二次 EnsureJWTSecret() = %v, %v; want false, nil", changed, err)
	}
	if cfg.JWTSecret != first {
		t.Fatalf("第二次读取的密钥不一致")
	}
}

func TestEnsureJWTSecretRegeneratesWhenFileHasNoValue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, jwtSecretFileName)
	if err := os.WriteFile(path, []byte(jwtSecretFileHead+"\n# 只有注释\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	changed, err := EnsureJWTSecret(cfg, dir)
	if err != nil || !changed {
		t.Fatalf("EnsureJWTSecret() = %v, %v; want true, nil", changed, err)
	}
	if len(cfg.JWTSecret) != 64 {
		t.Fatalf("生成的密钥长度 = %d, want 64", len(cfg.JWTSecret))
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), cfg.JWTSecret) {
		t.Fatalf("无值文件未被写入新密钥：err=%v", err)
	}
}

func TestEnsureJWTSecretRejectsInvalidPersistedValueWithoutOverwriting(t *testing.T) {
	cases := map[string]string{
		"过短":  "short",
		"占位值": "change-me-in-production-at-least-32-bytes",
		"多个值": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\naaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, jwtSecretFileName)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{JWTSecret: strings.Repeat("x", 40)}
			changed, err := EnsureJWTSecret(cfg, dir)
			if err == nil || changed {
				t.Fatalf("EnsureJWTSecret() = %v, %v; want error", changed, err)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil || string(data) != content {
				t.Fatalf("无效文件被覆盖：err=%v", readErr)
			}
			if cfg.JWTSecret != strings.Repeat("x", 40) {
				t.Fatalf("错误时不应修改配置中的密钥")
			}
		})
	}
}

func TestEnsureJWTSecretCreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	cfg := &Config{}
	if _, err := EnsureJWTSecret(cfg, dir); err != nil {
		t.Fatalf("EnsureJWTSecret() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, jwtSecretFileName)); err != nil {
		t.Fatalf("数据目录未创建或密钥文件缺失：%v", err)
	}
}

func TestEnsureJWTSecretRejectsUnreadablePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, jwtSecretFileName), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	if _, err := EnsureJWTSecret(cfg, dir); err == nil {
		t.Fatal("密钥路径为目录时应返回错误")
	}
}
