package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	jwtSecretFileName = ".jwt_secret"
	jwtSecretBytes    = 32
	jwtSecretFileHead = "# BeeHive JWT 签名密钥，请勿手动编辑（DO NOT EDIT）。\n" +
		"# 本文件由程序自动生成并维护，请随数据卷一并备份。\n"
)

// EnsureJWTSecret 以 dataDir/.jwt_secret 为唯一权威密钥文件：文件存在且有值时
// 直接读取，忽略环境变量；文件缺失或没有有效值时，仅为了从 BeeCount-Cloud 迁移
// 时沿用源服务的强 JWT_SECRET 环境值而把它一次性写入文件，否则用密码学安全随机源
// 生成 64 位十六进制值并以 0600 写入。文件存在但值无效时返回错误，不静默覆盖。
// 返回 true 表示本次写入了文件。
func EnsureJWTSecret(cfg *Config, dataDir string) (bool, error) {
	if cfg == nil {
		return false, errors.New("配置为空")
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "/data"
	}
	secretPath := filepath.Join(dataDir, jwtSecretFileName)
	secret, found, err := readJWTSecretFile(secretPath)
	if err != nil {
		return false, err
	}
	if found {
		cfg.JWTSecret = secret
		return false, nil
	}

	secret = cfg.JWTSecret
	if !isStrongJWTSecret(secret) {
		raw := make([]byte, jwtSecretBytes)
		if _, err := rand.Read(raw); err != nil {
			return false, fmt.Errorf("生成 JWT 密钥：%w", err)
		}
		secret = hex.EncodeToString(raw)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return false, fmt.Errorf("创建数据目录 %s：%w", dataDir, err)
	}
	if err := os.WriteFile(secretPath, []byte(jwtSecretFileHead+secret+"\n"), 0o600); err != nil {
		return false, fmt.Errorf("写入 JWT 密钥文件 %s：%w", secretPath, err)
	}
	if err := os.Chmod(secretPath, 0o600); err != nil {
		return false, fmt.Errorf("设置 JWT 密钥文件权限：%w", err)
	}
	cfg.JWTSecret = secret
	return true, nil
}

// readJWTSecretFile 读取密钥文件：忽略空白和 # 注释行，只接受唯一一个有效值。
// found=false 表示文件不存在或没有值；文件存在但值过短/为占位值时返回错误，
// 避免覆盖用户手工挂载但写错的密钥。
func readJWTSecretFile(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("读取 JWT 密钥文件 %s：%w", path, err)
	}
	var secret string
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if secret != "" {
			return "", false, fmt.Errorf("JWT 密钥文件 %s 包含多个值", path)
		}
		secret = trimmed
	}
	if secret == "" {
		return "", false, nil
	}
	if !isStrongJWTSecret(secret) {
		return "", false, fmt.Errorf("JWT 密钥文件 %s 的值无效或短于 32 字节", path)
	}
	return secret, true, nil
}

func isStrongJWTSecret(value string) bool {
	cfg := Config{JWTSecret: value}
	return !cfg.IsDefaultJWTSecret() && !cfg.IsWeakJWTSecret()
}
