package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// AllowedBackendFields 是 backend_type → 允许的 config 字段白名单（上游 rclone_config.py）。
var AllowedBackendFields = map[string]map[string]bool{
	"s3": {
		"provider": true, "access_key_id": true, "secret_access_key": true,
		"region": true, "endpoint": true, "bucket": true,
	},
	"b2":       {"account": true, "key": true, "bucket": true},
	"drive":    {"client_id": true, "client_secret": true, "scope": true, "token": true, "root_folder_id": true},
	"onedrive": {"client_id": true, "client_secret": true, "token": true, "drive_id": true, "drive_type": true},
	"dropbox":  {"client_id": true, "client_secret": true, "token": true},
	"webdav":   {"url": true, "vendor": true, "user": true, "pass": true},
	"sftp":     {"host": true, "user": true, "pass": true, "port": true, "key_file": true},
	"ftp":      {"host": true, "user": true, "pass": true, "port": true},
	"alias":    {"remote": true},
	"local":    {},
}

// SensitiveFields 存 DB 时作为 _secrets 字段、config_summary 里显示为 ******。
var SensitiveFields = map[string]bool{
	"secret_access_key": true,
	"key":               true,
	"client_secret":     true,
	"token":             true,
	"pass":              true,
	"password":          true,
}

// PathPrefixFields 不写入 rclone.conf，只作为路径前缀拼到 `<remote>:<bucket>/<file>`。
var PathPrefixFields = map[string]bool{"bucket": true}

// AgePassphraseKey 是 age/zip passphrase 在 _secrets 里的 key 名（不是 backend 字段）。
const AgePassphraseKey = "age_passphrase"

// SplitConfig 把用户提交的 config 拆成 (non_sensitive, sensitive_plain)。
// 所有字符串值 strip 首尾空白；空值跳过（false 保留）；s3 endpoint 归一为 scheme://host。
func SplitConfig(backendType string, config map[string]string) (map[string]any, map[string]string) {
	allowed := AllowedBackendFields[backendType]
	bucketField := strings.TrimSpace(config["bucket"])
	nonSensitive := map[string]any{}
	sensitive := map[string]string{}
	keys := make([]string, 0, len(config))
	for k := range config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowed[k] {
			continue
		}
		v := config[k]
		clean := strings.TrimSpace(v)
		if clean == "" {
			continue
		}
		if backendType == "s3" && k == "endpoint" {
			clean = NormalizeS3Endpoint(clean)
		}
		if SensitiveFields[k] {
			sensitive[k] = clean
		} else {
			nonSensitive[k] = clean
		}
	}
	if backendType == "s3" {
		provider, _ := nonSensitive["provider"].(string)
		if (provider == "Cloudflare" || provider == "Other") && nonSensitive["region"] == nil {
			nonSensitive["region"] = "auto"
		}
	}
	_ = bucketField
	return nonSensitive, sensitive
}

// NormalizeS3Endpoint 把 https://host/path[/] 归一到 https://host。
func NormalizeS3Endpoint(endpoint string) string {
	if endpoint == "" {
		return endpoint
	}
	s := strings.TrimSpace(endpoint)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		protocolEnd := strings.Index(s, "://") + 3
		if slash := strings.Index(s[protocolEnd:], "/"); slash >= 0 {
			return s[:protocolEnd+slash]
		}
	}
	return s
}

// SanitizeConfigSummary 从提交的 config 里挑出允许字段；敏感字段值打码为 ******。
func SanitizeConfigSummary(backendType string, config map[string]string) map[string]any {
	allowed := AllowedBackendFields[backendType]
	out := map[string]any{}
	keys := make([]string, 0, len(config))
	for k := range config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowed[k] {
			continue
		}
		if SensitiveFields[k] {
			out[k] = "******"
		} else {
			out[k] = config[k]
		}
	}
	return out
}

// Remote 是 backup_remotes 的一行。
type Remote struct {
	ID            int64
	UserID        string
	Name          string
	BackendType   string
	Encrypted     bool
	ConfigSummary string
	LastTestAt    *string
	LastTestOK    *bool
	LastTestError *string
	CreatedAt     string
	UpdatedAt     string
}

// GetAgePassphrase 从 ConfigSummary._secrets 取 age passphrase。
func GetAgePassphrase(r *Remote) *string {
	_, secrets := parseConfigSummary(r.ConfigSummary)
	if v, ok := secrets[AgePassphraseKey]; ok && v != "" {
		return &v
	}
	return nil
}

func parseConfigSummary(raw string) (map[string]any, map[string]string) {
	cfg := map[string]any{}
	secrets := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return cfg, secrets
	}
	var parsed map[string]any
	if err := pyjson.DecodeUseNumber([]byte(raw), &parsed); err != nil || parsed == nil {
		return cfg, secrets
	}
	if s, ok := parsed["_secrets"].(map[string]any); ok {
		for k, v := range s {
			if v == nil {
				continue
			}
			secrets[k] = pyStr(v)
		}
	}
	delete(parsed, "_secrets")
	return parsed, secrets
}

func marshalConfigSummary(cfg map[string]any, secrets map[string]string) (string, error) {
	out := map[string]any{}
	maps.Copy(out, cfg)
	sec := map[string]any{}
	for k, v := range secrets {
		sec[k] = v
	}
	out["_secrets"] = sec
	raw, err := pyjson.Dumps(out)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// rcloneRemoteName 返回配置段与命令行共用的隔离 remote 名。
//
// 用户可自由命名 remote，同名不可避免；配置段只使用全局唯一的 remote ID，
// 避免两个用户的同名 remote 在共享 rclone.conf 中互相覆盖或串用凭据。
// 尚未落库的测试对象（ID=0）保留名称，便于纯路径函数单测。
func rcloneRemoteName(r *Remote) string {
	if r == nil {
		return ""
	}
	if r.ID > 0 {
		return fmt.Sprintf("bh_r%d", r.ID)
	}
	return r.Name
}

// RemotePath 是 rclone 命令行完整目标：`<name>:<bucket>/<filename>` 或 `<name>:<filename>`。
func RemotePath(r *Remote, filename string) string {
	cfg, _ := parseConfigSummary(r.ConfigSummary)
	if bucket, ok := cfg["bucket"].(string); ok && strings.TrimSpace(bucket) != "" {
		return fmt.Sprintf("%s:%s/%s", rcloneRemoteName(r), strings.TrimSpace(bucket), filename)
	}
	return fmt.Sprintf("%s:%s", rcloneRemoteName(r), filename)
}

// RemoteRoot 是 lsjson/路径 root 操作：`<name>:<bucket>/` 或 `<name>:`。
func RemoteRoot(r *Remote) string {
	cfg, _ := parseConfigSummary(r.ConfigSummary)
	if bucket, ok := cfg["bucket"].(string); ok && strings.TrimSpace(bucket) != "" {
		return fmt.Sprintf("%s:%s/", rcloneRemoteName(r), strings.TrimSpace(bucket))
	}
	return rcloneRemoteName(r) + ":"
}

// RcloneConfigManager 管理单个 rclone.conf 的原子重写与读取。
type RcloneConfigManager struct {
	ConfPath string
	Binary   string
}

// NewRcloneConfigManager 构造 rclone 配置管理器；binary 为空时使用 rclone。
func NewRcloneConfigManager(confPath, binary string) *RcloneConfigManager {
	if strings.TrimSpace(binary) == "" {
		binary = "rclone"
	}
	return &RcloneConfigManager{ConfPath: confPath, Binary: binary}
}

func (m *RcloneConfigManager) ensureDir() error {
	dir := filepath.Dir(m.ConfPath)
	if dir == "" || dir == "." {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

// ReadText 读当前 conf 文本；文件不存在返回空串。
func (m *RcloneConfigManager) ReadText() (string, error) {
	lock := rcloneFileLockFor(m.ConfPath)
	lock.RLock()
	defer lock.RUnlock()
	raw, err := os.ReadFile(m.ConfPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(raw), nil
}

// RevealPassword 跑 `rclone reveal <obscured>`；失败/非 UTF-8 → ""（表示不是 obscured，保持原值）。
func (m *RcloneConfigManager) RevealPassword(obscured string) string {
	return m.RevealPasswordContext(context.Background(), obscured)
}

// RevealPasswordContext 同 RevealPassword，子进程随调用方 ctx 取消。
func (m *RcloneConfigManager) RevealPasswordContext(ctx context.Context, obscured string) string {
	if obscured == "" {
		return ""
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, m.Binary, "reveal", obscured)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Run(); err != nil {
		return ""
	}
	raw := stdout.Bytes()
	if !utf8.Valid(raw) {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// ObscurePassword 跑 `rclone obscure <plain>`。
func (m *RcloneConfigManager) ObscurePassword(plain string) (string, error) {
	return m.ObscurePasswordContext(context.Background(), plain)
}

// ObscurePasswordContext 同 ObscurePassword，子进程随调用方 ctx 取消。
func (m *RcloneConfigManager) ObscurePasswordContext(ctx context.Context, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, m.Binary, "obscure", plain)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rclone obscure: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// RewriteFromDB 读 DB 里该用户所有 BackupRemote，生成完整 rclone.conf 并原子写入。
// 历史 obscured secrets 在事务外 reveal 后用短事务回写 DB 为明文（repairSecrets）。
func (m *RcloneConfigManager) RewriteFromDB(ctx context.Context, st *store.Store, userID string) error {
	return m.rewriteFromDB(ctx, st, userID, true)
}

// rclonePathLocks 按规范化 ConfPath 串行化重写；多个 Manager 指向同一文件也共享同一把锁。
var (
	rclonePathLocks sync.Map // 键为规范化路径，值为写互斥锁。
	rcloneFileLocks sync.Map // 键为规范化路径，值为读写锁。
)

func rcloneLockFor(confPath string) *sync.Mutex {
	key := filepath.Clean(confPath)
	if abs, err := filepath.Abs(confPath); err == nil {
		key = filepath.Clean(abs)
	}
	v, _ := rclonePathLocks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func rcloneFileLockFor(confPath string) *sync.RWMutex {
	key := filepath.Clean(confPath)
	if abs, err := filepath.Abs(confPath); err == nil {
		key = filepath.Clean(abs)
	}
	v, _ := rcloneFileLocks.LoadOrStore(key, &sync.RWMutex{})
	return v.(*sync.RWMutex)
}

func (m *RcloneConfigManager) rewriteFromDB(ctx context.Context, st *store.Store, userID string, repairSecrets bool) error {
	lock := rcloneLockFor(m.ConfPath)
	lock.Lock()
	defer lock.Unlock()

	// 1) 事务外只读快照：读完立即 Close rows，不能在持有连接时再开写事务或起子进程。
	// 共享 conf 必须包含所有用户：否则 A 的重写会把 B 的段删掉，令并发中的 B 操作
	// 找不到 remote 甚至按同名段用到 A 的凭据。段名用 remote ID 隔离。
	rows, err := st.ReadDB().QueryContext(ctx, `SELECT id, user_id, name, backend_type, encrypted,
		config_summary, last_test_at, last_test_ok, last_test_error, created_at, updated_at
		FROM backup_remotes ORDER BY id ASC`)
	if err != nil {
		return err
	}
	remotes := make([]Remote, 0)
	for rows.Next() {
		var (
			r           Remote
			encrypted   int
			summary     sql.NullString
			lastTestAt  sql.NullString
			lastTestOK  sql.NullInt64
			lastTestErr sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.BackendType, &encrypted,
			&summary, &lastTestAt, &lastTestOK, &lastTestErr, &r.CreatedAt, &r.UpdatedAt); err != nil {
			_ = rows.Close()
			return err
		}
		r.Encrypted = encrypted != 0
		r.ConfigSummary = summary.String
		if lastTestAt.Valid {
			v := lastTestAt.String
			r.LastTestAt = &v
		}
		if lastTestOK.Valid {
			v := lastTestOK.Int64 != 0
			r.LastTestOK = &v
		}
		if lastTestErr.Valid {
			v := lastTestErr.String
			r.LastTestError = &v
		}
		remotes = append(remotes, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// 2) 事务外执行 reveal/obscure 并组装 conf 内容与回写项。
	var content strings.Builder
	type pendingUpdate struct {
		id         int64
		oldSummary string
		newSummary string
	}
	updates := make([]pendingUpdate, 0)
	for i := range remotes {
		r := &remotes[i]
		ownedByCaller := r.UserID == userID
		cfg, secrets := parseConfigSummary(r.ConfigSummary)
		cleanedSecrets := map[string]string{}
		plainSecrets := map[string]string{}
		secretKeys := make([]string, 0, len(secrets))
		for k := range secrets {
			secretKeys = append(secretKeys, k)
		}
		sort.Strings(secretKeys)
		for _, k := range secretKeys {
			stored := secrets[k]
			if repairSecrets && stored != "" {
				revealed := m.RevealPasswordContext(ctx, stored)
				if revealed != "" && revealed != stored {
					if ownedByCaller {
						cleanedSecrets[k] = revealed
					}
					stored = revealed
				} else {
					clean := strings.TrimSpace(stored)
					if clean != stored {
						if ownedByCaller {
							cleanedSecrets[k] = clean
						}
						stored = clean
					}
				}
			}
			plainSecrets[k] = stored
		}
		var section strings.Builder
		section.WriteString("[" + rcloneRemoteName(r) + "]\n")
		section.WriteString("type = " + r.BackendType + "\n")
		cfgKeys := make([]string, 0, len(cfg))
		for k := range cfg {
			cfgKeys = append(cfgKeys, k)
		}
		sort.Strings(cfgKeys)
		for _, k := range cfgKeys {
			if strings.HasPrefix(k, "_") || SensitiveFields[k] || PathPrefixFields[k] {
				continue
			}
			v := cfg[k]
			var s string
			if str, ok := v.(string); ok {
				s = strings.TrimSpace(str)
			} else {
				s = fmt.Sprint(v)
			}
			section.WriteString(k + " = " + s + "\n")
		}
		secretWriteKeys := make([]string, 0, len(plainSecrets))
		for k := range plainSecrets {
			secretWriteKeys = append(secretWriteKeys, k)
		}
		sort.Strings(secretWriteKeys)
		for _, k := range secretWriteKeys {
			v := plainSecrets[k]
			if k == AgePassphraseKey || k == "password" || k == "password2" {
				continue
			}
			if k == "pass" && (r.BackendType == "webdav" || r.BackendType == "sftp" || r.BackendType == "ftp") {
				if obscured, err := m.ObscurePasswordContext(ctx, v); err == nil && obscured != "" {
					section.WriteString(k + " = " + obscured + "\n")
				} else {
					section.WriteString(k + " = " + v + "\n")
				}
			} else {
				section.WriteString(k + " = " + v + "\n")
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		section.WriteString("\n")
		content.WriteString(section.String())
		if len(cleanedSecrets) > 0 {
			maps.Copy(secrets, cleanedSecrets)
			newSummary, err := marshalConfigSummary(cfg, secrets)
			if err != nil {
				return err
			}
			updates = append(updates, pendingUpdate{id: r.ID, oldSummary: r.ConfigSummary, newSummary: newSummary})
		}
	}
	// 3) 短事务原子回写修复后的 config_summary；旧 summary 已变则跳过，避免覆盖并发更新。
	if len(updates) > 0 {
		err := st.WithTx(ctx, func(tx *sql.Tx) error {
			for _, u := range updates {
				if _, err := tx.ExecContext(ctx,
					`UPDATE backup_remotes SET config_summary = ? WHERE id = ? AND COALESCE(config_summary, '') = ?`,
					u.newSummary, u.id, u.oldSummary); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	// 4) 原子写 conf：同目录唯一临时文件 → chmod/sync/close → rename。
	if err := m.ensureDir(); err != nil {
		return err
	}
	return writeFileAtomic(m.ConfPath, []byte(content.String()), 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	lock := rcloneFileLockFor(path)
	lock.Lock()
	defer lock.Unlock()
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".rclone-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameWithRetry(tmpName, path); err != nil {
		return err
	}
	done = true
	return nil
}

// renameWithRetry 在 Windows 上对瞬时共享冲突（杀毒/索引/并发关闭句柄）做短暂重试。
func renameWithRetry(from, to string) error {
	var err error
	for range 40 {
		err = os.Rename(from, to)
		if err == nil {
			return nil
		}
		transient := errors.Is(err, os.ErrPermission)
		if !transient {
			msg := strings.ToLower(err.Error())
			transient = strings.Contains(msg, "access is denied") ||
				strings.Contains(msg, "being used by another process") ||
				strings.Contains(msg, "sharing violation")
		}
		if !transient {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
	return err
}

func lastRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[len(runes)-n:])
}

// TestPath 跑 `rclone lsd <path> --max-depth 1 -vv` 验证连通性。
func (m *RcloneConfigManager) TestPath(path string) (bool, *string, []string) {
	return m.TestPathContext(context.Background(), path)
}

// TestPathContext 同 TestPath，子进程随调用方 ctx 取消。
func (m *RcloneConfigManager) TestPathContext(ctx context.Context, path string) (bool, *string, []string) {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, m.Binary, "--config", m.ConfPath, "lsd", path, "--max-depth", "1", "-vv")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Start()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			msg := "rclone binary not found: " + m.Binary
			return false, &msg, nil
		}
		msg := err.Error()
		return false, &msg, nil
	}
	waitErr := cmd.Wait()
	if runCtx.Err() == context.DeadlineExceeded {
		msg := "rclone timed out (30s)"
		return false, &msg, nil
	}
	if runCtx.Err() == context.Canceled {
		msg := "rclone canceled"
		return false, &msg, nil
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = "rclone failed"
		}
		msg = lastRunes(msg, 1500)
		return false, &msg, nil
	}
	listing := make([]string, 0)
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Python: line.strip().split(maxsplit=4)[-1] —— 取第 5 段（含其后剩余子串）。
		parts := splitMaxsplitWhitespace(trimmed, 4)
		if len(parts) > 0 {
			listing = append(listing, parts[len(parts)-1])
		}
	}
	if len(listing) > 50 {
		listing = listing[:50]
	}
	return true, nil, listing
}

// splitMaxsplitWhitespace 对齐 Python str.split(maxsplit=n)：最多 n+1 段，最后一段保留剩余子串。
func splitMaxsplitWhitespace(s string, n int) []string {
	isSpace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
	}
	out := make([]string, 0, n+1)
	i := 0
	for i < len(s) {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		if len(out) == n {
			out = append(out, s[i:])
			break
		}
		start := i
		for i < len(s) && !isSpace(s[i]) {
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}
