// Package bootstrapadmin 在空库首次启动时创建一个管理员账号。
//
// 上游语义（third_party/BeeCount-Cloud/src/bootstrap_admin.py:85-124）：
//   - 只要 users 表里已有任意账号就跳过，不覆盖密码、不追加管理员；
//   - BOOTSTRAP_ADMIN_EMAIL / BOOTSTRAP_ADMIN_PASSWORD 同时非空时使用它们；
//   - 否则生成 owner@example.com + 16 位随机强密码，并把凭证写到
//     <DATA_DIR>/.initial_admin_password（0600）。
//
// 与上游的差异：环境变量凭证按注册接口的规则校验（邮箱 trim+lower、域名含点；
// 密码至少 6 个字符），不合法时拒绝创建并让启动继续；本包不写日志，自动生成的
// 明文密码只放在 Result.GeneratedPassword 里交给启动代码首次输出一次；
// 只给一个环境变量时视为配置错误，不静默改走自动生成。
package bootstrapadmin

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	// EnvEmail 是初始管理员邮箱的环境变量名。
	EnvEmail = "BOOTSTRAP_ADMIN_EMAIL"
	// EnvPassword 是初始管理员密码的环境变量名。
	EnvPassword = "BOOTSTRAP_ADMIN_PASSWORD"

	// PasswordFileName 与上游 bootstrap_admin._PASSWORD_FILE_NAME 一致。
	PasswordFileName = ".initial_admin_password"
	// DefaultEmail 与上游 bootstrap_admin._DEFAULT_EMAIL 一致。
	DefaultEmail = "owner@example.com"
	// GeneratedPasswordLength 与上游 16 位随机密码一致。
	GeneratedPasswordLength = 16
	// MinPasswordRunes 与上游注册 schema Field(min_length=6) 一致。
	MinPasswordRunes = 6

	passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// Alphabet 长度 62；只接受 0..247 的随机字节以消除取模偏差。
	alphabetAcceptLimit = 248
)

// Status 描述一次初始化的结果，便于启动日志与测试断言。
type Status string

const (
	// StatusCreatedFromEnv 表示初始管理员由环境变量创建。
	StatusCreatedFromEnv Status = "created_from_env"
	// StatusCreatedGenerated 表示初始管理员由随机生成密码创建。
	StatusCreatedGenerated Status = "created_generated"
	// StatusSkippedExisting 表示已存在用户，跳过初始化。
	StatusSkippedExisting Status = "skipped_existing_users"
	// StatusInvalidEnv 表示初始管理员环境变量配置无效。
	StatusInvalidEnv Status = "invalid_env"
	// StatusFailed 表示初始化失败。
	StatusFailed Status = "failed"
)

// Options 允许启动代码与测试注入环境、时钟、数据目录与随机源。
type Options struct {
	Now     func() time.Time
	Getenv  func(string) string
	DataDir string
	Rand    io.Reader
}

// Result 是一次初始化的结果；只有本次新建且密码是自动生成时，
// GeneratedPassword 才带明文，供首次启动输出给管理员后立即改密。
type Result struct {
	Created      bool
	Status       Status
	Email        string
	Source       string // 取值：env | auto-generated
	PasswordFile string
	// GeneratedPassword 仅在本次自动生成管理员时非空；不落日志、不进状态文件。
	GeneratedPassword string
	EnvConfigured     bool
}

// EnsureAdmin 在库里没有任何用户时创建一个管理员。幂等、事务内复查空库。
func EnsureAdmin(ctx context.Context, st *store.Store, opts Options) (Result, error) {
	if st == nil {
		return Result{Status: StatusFailed}, errors.New("bootstrapadmin: 缺少存储")
	}
	opts = withDefaults(opts)

	anyUser, err := st.HasAnyUser(ctx)
	if err != nil {
		return Result{Status: StatusFailed}, fmt.Errorf("bootstrapadmin: %w", err)
	}
	rawEmail := opts.Getenv(EnvEmail)
	password := opts.Getenv(EnvPassword)
	envConfigured := rawEmail != "" || password != ""
	if anyUser {
		return Result{Status: StatusSkippedExisting, EnvConfigured: envConfigured}, nil
	}

	trimmedEmail := strings.TrimSpace(rawEmail)
	email := strings.ToLower(trimmedEmail)
	var source string
	switch {
	case email != "" && password != "":
		if !validEmail(email) {
			return Result{Status: StatusInvalidEnv, Email: email, EnvConfigured: true},
				fmt.Errorf("bootstrapadmin: %s 格式不合法（需含 @ 且 @ 后的域名含 .）", EnvEmail)
		}
		if utf8.RuneCountInString(password) < MinPasswordRunes {
			return Result{Status: StatusInvalidEnv, Email: email, EnvConfigured: true},
				fmt.Errorf("bootstrapadmin: %s 至少需要 %d 个字符", EnvPassword, MinPasswordRunes)
		}
		source = "env"
	case email == "" && password == "":
		// 上游零配置分支：随机密码同步落盘，并只在本次返回给启动代码输出到 stdout；本包不写日志。
		email = DefaultEmail
		password, err = generatePassword(opts.Rand, GeneratedPasswordLength)
		if err != nil {
			return Result{Status: StatusFailed, EnvConfigured: envConfigured}, fmt.Errorf("bootstrapadmin: 生成随机密码：%w", err)
		}
		source = "auto-generated"
	default:
		return Result{Status: StatusInvalidEnv, Email: email, EnvConfigured: true},
			fmt.Errorf("bootstrapadmin: %s 与 %s 必须同时设置且非空", EnvEmail, EnvPassword)
	}

	passwordHash, err := security.HashPassword(password)
	if err != nil {
		return Result{Status: StatusFailed, Email: email, EnvConfigured: envConfigured}, fmt.Errorf("bootstrapadmin: 计算密码哈希：%w", err)
	}
	now := opts.Now()
	user := &store.User{
		ID:           uuid.NewString(),
		Email:        email,
		PasswordHash: passwordHash,
		IsAdmin:      true,
		IsEnabled:    true,
		CreatedAt:    now,
	}

	created := false
	passwordFile := ""
	err = st.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := store.HasAnyUserTx(ctx, tx)
		if err != nil {
			return err
		}
		if existing {
			return nil
		}
		byEmail, err := store.UserByEmailTx(ctx, tx, email)
		if err != nil {
			return err
		}
		if byEmail != nil {
			return nil
		}
		if source == "auto-generated" {
			path, err := persistPassword(opts.DataDir, email, password)
			if err != nil {
				return err
			}
			passwordFile = path
		}
		if err := store.InsertUserTx(ctx, tx, user); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		// 事务回滚后，本次刚写下的自动生成凭证文件不再对应任何账号。
		if passwordFile != "" {
			_ = os.Remove(passwordFile)
		}
		return Result{Status: StatusFailed, Email: email, EnvConfigured: envConfigured}, fmt.Errorf("bootstrapadmin: %w", err)
	}
	if !created {
		if passwordFile != "" {
			_ = os.Remove(passwordFile)
		}
		return Result{Status: StatusSkippedExisting, Email: email, EnvConfigured: envConfigured}, nil
	}
	status := StatusCreatedFromEnv
	if source == "auto-generated" {
		status = StatusCreatedGenerated
	}
	result := Result{
		Created:       true,
		Status:        status,
		Email:         email,
		Source:        source,
		PasswordFile:  passwordFile,
		EnvConfigured: envConfigured,
	}
	if source == "auto-generated" {
		result.GeneratedPassword = password
	}
	return result, nil
}

func withDefaults(opts Options) Options {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.DataDir == "" {
		opts.DataDir = config.DataDir()
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	return opts
}

// validEmail 与 routers.normalizeEmail / 上游 AuthRegisterRequest.validate_email 同规则。
func validEmail(normalized string) bool {
	at := strings.LastIndex(normalized, "@")
	return at >= 0 && strings.Contains(normalized[at+1:], ".")
}

func generatePassword(rng io.Reader, length int) (string, error) {
	out := make([]byte, 0, length)
	buf := make([]byte, length*2)
	for len(out) < length {
		if _, err := io.ReadFull(rng, buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= alphabetAcceptLimit {
				continue
			}
			out = append(out, passwordAlphabet[int(b)%len(passwordAlphabet)])
			if len(out) == length {
				break
			}
		}
	}
	return string(out), nil
}

// persistPassword 按上游格式写入凭证文件，尽力收紧到 0600。
func persistPassword(dataDir, email, password string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("创建凭证目录 %s：%w", dataDir, err)
	}
	target := filepath.Join(dataDir, PasswordFileName)
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("写入初始管理员凭证 %s：%w", target, err)
	}
	content := fmt.Sprintf("email: %s\npassword: %s\n", email, password)
	if _, err := io.WriteString(file, content); err != nil {
		_ = file.Close()
		_ = os.Remove(target)
		return "", fmt.Errorf("写入初始管理员凭证 %s：%w", target, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(target)
		return "", fmt.Errorf("关闭初始管理员凭证 %s：%w", target, err)
	}
	// 与上游一致：chmod 失败不让已创建的账号失去凭证；POSIX 上 OpenFile 已按 0600 新建。
	_ = os.Chmod(target, 0o600)
	return target, nil
}
