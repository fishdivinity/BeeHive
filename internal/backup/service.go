package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pathutil"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// Notifier 是 WebSocket 广播接口；路由层用 WSHub 实现。
type Notifier interface {
	BroadcastToUser(userID string, payload map[string]any) error
}

// Progress 是 rclone 进度事件（--use-json-log stats 行）。
type Progress struct {
	BytesTransferred int64
	BytesTotal       int64
	Speed            float64
	ETASeconds       *int64
	FilesTransferred int64
	FilesTotal       int64
}

// RcloneClient 抽象 rclone.conf 生成、连通性测试与 rclone 子进程执行；测试可注入 fake。
type RcloneClient interface {
	RewriteFromDB(ctx context.Context, st *store.Store, userID string) error
	ReadText() (string, error)
	RevealPassword(ctx context.Context, obscured string) string
	TestPath(ctx context.Context, path string) (ok bool, errMsg *string, listing []string)
	CopyTo(ctx context.Context, srcPath, dstPath string, onProgress func(Progress), timeout time.Duration) (rc int, logText string)
	LsJSON(ctx context.Context, remote string, maxDepth int) ([]map[string]any, error)
	DeleteFile(ctx context.Context, remotePath string) error
}

// realRclone 用 RcloneConfigManager + RcloneRunner 实现 RcloneClient。
type realRclone struct {
	manager       *RcloneConfigManager
	binary        string
	logCaptureMax int
}

// NewRealRclone 构造生产 rclone 客户端。
func NewRealRclone(confPath, binary string) RcloneClient {
	return &realRclone{manager: NewRcloneConfigManager(confPath, binary), binary: binary}
}

// RewriteFromDB 按数据库中的远端配置原子重写 rclone.conf。
func (r *realRclone) RewriteFromDB(ctx context.Context, st *store.Store, userID string) error {
	return r.manager.RewriteFromDB(ctx, st, userID)
}

// ReadText 返回当前 rclone.conf 的文本内容。
func (r *realRclone) ReadText() (string, error) { return r.manager.ReadText() }

// RevealPassword 从 rclone 混淆文本中恢复密码。
func (r *realRclone) RevealPassword(ctx context.Context, obscured string) string {
	return r.manager.RevealPasswordContext(ctx, obscured)
}

// TestPath 校验远端路径是否可用，并返回对应的错误信息与日志。
func (r *realRclone) TestPath(ctx context.Context, path string) (bool, *string, []string) {
	return r.manager.TestPathContext(ctx, path)
}

func (r *realRclone) runner() *RcloneRunner {
	runner := NewRcloneRunner(r.binary, r.manager.ConfPath)
	if r.logCaptureMax > 0 {
		runner.LogCaptureMaxBytes = r.logCaptureMax
	}
	return runner
}

// CopyTo 执行 rclone copyto 并返回退出码与日志。
func (r *realRclone) CopyTo(ctx context.Context, srcPath, dstPath string, onProgress func(Progress), timeout time.Duration) (int, string) {
	rc, logText, err := r.runner().Run(ctx, []string{"copyto", srcPath, dstPath}, onProgress, timeout)
	if err != nil {
		if errors.Is(err, ErrRcloneTimeout) {
			return 1, "rclone timed out"
		}
		return 1, err.Error()
	}
	return rc, logText
}

// LsJSON 列出远端目录结构。
func (r *realRclone) LsJSON(ctx context.Context, remote string, maxDepth int) ([]map[string]any, error) {
	return r.runner().LsJSON(ctx, remote, maxDepth)
}

// DeleteFile 删除远端单个文件。
func (r *realRclone) DeleteFile(ctx context.Context, remotePath string) error {
	rc, out, err := r.runner().Run(ctx, []string{"deletefile", remotePath}, nil, 60*time.Second)
	if err != nil {
		return err
	}
	if rc != 0 {
		return &RcloneError{Msg: strings.TrimSpace(out)}
	}
	return nil
}

// Options 配置备份服务。
type Options struct {
	Now    func() time.Time
	Hub    Notifier
	Logger *slog.Logger
	Rclone RcloneClient
	// Scheduler 可注入；nil 时 New 创建但默认不自动 Start（由调用方决定）。
	Scheduler *Scheduler
}

// Service 是备份管理域。
type Service struct {
	st     *store.Store
	cfg    *config.Config
	now    func() time.Time
	hub    Notifier
	logger *slog.Logger
	rclone RcloneClient
	sched  *Scheduler

	runWG sync.WaitGroup

	restoreMu       sync.Mutex
	restoreInFlight map[int64]bool
	statusMu        sync.Mutex
}

// New 构造备份服务。
func New(st *store.Store, cfg *config.Config, opts ...func(*Options)) (*Service, error) {
	if st == nil {
		return nil, errors.New("backup 服务缺少存储")
	}
	if cfg == nil {
		return nil, errors.New("backup 服务缺少配置")
	}
	o := Options{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = loggingring.Named(slog.Default(), loggingring.NameBackupRunner)
	}
	if o.Rclone == nil {
		o.Rclone = NewRealRclone(pathutil.ExpandHome(strings.TrimSpace(cfg.RcloneConfigPath)), cfg.RcloneBinary)
	}
	s := &Service{
		st: st, cfg: cfg, now: o.Now, hub: o.Hub, logger: o.Logger, rclone: o.Rclone,
		restoreInFlight: map[int64]bool{},
	}
	if o.Scheduler != nil {
		s.sched = o.Scheduler
	} else {
		s.sched = NewScheduler(s)
	}
	return s, nil
}

// WithNow 注入时钟。
func WithNow(now func() time.Time) func(*Options) {
	return func(o *Options) {
		if now != nil {
			o.Now = now
		}
	}
}

// WithHub 注入 WS 广播器。
func WithHub(hub Notifier) func(*Options) { return func(o *Options) { o.Hub = hub } }

// WithLogger 注入日志器。
func WithLogger(logger *slog.Logger) func(*Options) {
	return func(o *Options) {
		if logger != nil {
			o.Logger = logger
		}
	}
}

// WithRclone 注入 rclone 客户端（测试）。
func WithRclone(c RcloneClient) func(*Options) {
	return func(o *Options) {
		if c != nil {
			o.Rclone = c
		}
	}
}

// WithScheduler 注入调度器（测试/共享）。
func WithScheduler(sched *Scheduler) func(*Options) {
	return func(o *Options) { o.Scheduler = sched }
}

// Now 返回服务时钟。
func (s *Service) Now() time.Time { return s.now().UTC() }

// Scheduler 返回调度器。
func (s *Service) Scheduler() *Scheduler { return s.sched }

// Wait 等待后台任务（测试用）。
func (s *Service) Wait() { s.runWG.Wait() }

func (s *Service) formatTime(t time.Time) string { return httpx.FormatTime(t) }

func (s *Service) nowText() string { return store.FormatTime(s.Now()) }

func (s *Service) push(userID string, event map[string]any) {
	if s.hub == nil || userID == "" {
		return
	}
	if err := s.hub.BroadcastToUser(userID, event); err != nil {
		s.logger.Warn("backup ws push failed", "user_id", userID, "error", err)
	}
}

func apiErr(status int, message string) *httpx.APIError {
	return httpx.NewError(status, message)
}

func (s *Service) internalErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if api, ok := errors.AsType[*httpx.APIError](err); ok {
		return api
	}
	s.logger.Error("backup internal error", "op", op, "error", err)
	return apiErr(http.StatusInternalServerError, "Internal server error")
}

func (s *Service) stagingRoot() string {
	root := pathutil.ExpandHome(strings.TrimSpace(s.cfg.BackupStagingDir))
	if root == "" {
		root = "./data/backup-staging"
	}
	return root
}

func (s *Service) restoreRoot() string {
	root := pathutil.ExpandHome(strings.TrimSpace(s.cfg.RestoreDir))
	if root == "" {
		root = "./data/restore"
	}
	return root
}

func (s *Service) attachmentRoot() string {
	root := pathutil.ExpandHome(strings.TrimSpace(s.cfg.AttachmentStorageDir))
	if root == "" {
		root = "./data/attachments"
	}
	return root
}

// ---- 数据库行读取 ----

func scanRemoteRow(scanner interface{ Scan(dest ...any) error }) (*Remote, error) {
	var (
		r           Remote
		encrypted   int
		summary     sql.NullString
		lastTestAt  sql.NullString
		lastTestOK  sql.NullInt64
		lastTestErr sql.NullString
	)
	if err := scanner.Scan(&r.ID, &r.UserID, &r.Name, &r.BackendType, &encrypted,
		&summary, &lastTestAt, &lastTestOK, &lastTestErr, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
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
	return &r, nil
}

const remoteSelectCols = `id, user_id, name, backend_type, encrypted, config_summary,
	last_test_at, last_test_ok, last_test_error, created_at, updated_at`

func (s *Service) remoteByID(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id int64,
) (*Remote, error) {
	row, err := scanRemoteRow(q.QueryRowContext(ctx, `SELECT `+remoteSelectCols+` FROM backup_remotes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

// RemoteOut 是 BackupRemoteOut 响应。
type RemoteOut struct {
	ID            int64          `json:"id"`
	Name          string         `json:"name"`
	BackendType   string         `json:"backend_type"`
	Encrypted     bool           `json:"encrypted"`
	ConfigSummary map[string]any `json:"config_summary"`
	LastTestAt    *string        `json:"last_test_at"`
	LastTestOK    *bool          `json:"last_test_ok"`
	LastTestError *string        `json:"last_test_error"`
	CreatedAt     string         `json:"created_at"`
}

func (s *Service) buildRemoteOut(r *Remote) RemoteOut {
	summary := map[string]any{}
	if strings.TrimSpace(r.ConfigSummary) != "" {
		var parsed map[string]any
		if err := pyjson.DecodeUseNumber([]byte(r.ConfigSummary), &parsed); err == nil && parsed != nil {
			delete(parsed, "_secrets")
			summary = parsed
		}
	}
	out := RemoteOut{
		ID: r.ID, Name: r.Name, BackendType: r.BackendType, Encrypted: r.Encrypted,
		ConfigSummary: summary, LastTestOK: r.LastTestOK, LastTestError: r.LastTestError,
	}
	if r.LastTestAt != nil {
		if t, err := store.ParseTime(*r.LastTestAt); err == nil {
			v := s.formatTime(t)
			out.LastTestAt = &v
		} else {
			out.LastTestAt = r.LastTestAt
		}
	}
	if t, err := store.ParseTime(r.CreatedAt); err == nil {
		out.CreatedAt = s.formatTime(t)
	} else {
		out.CreatedAt = r.CreatedAt
	}
	return out
}

// ListRemotes 列当前 admin 自己的 remote（id ASC）。
func (s *Service) ListRemotes(ctx context.Context, userID string) ([]RemoteOut, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT `+remoteSelectCols+` FROM backup_remotes
		WHERE user_id = ? ORDER BY id ASC`, userID)
	if err != nil {
		return nil, s.internalErr("list remotes", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]RemoteOut, 0)
	for rows.Next() {
		r, err := scanRemoteRow(rows)
		if err != nil {
			return nil, s.internalErr("scan remote", err)
		}
		out = append(out, s.buildRemoteOut(r))
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("list remotes rows", err)
	}
	return out, nil
}

// RemoteCreateInput 是创建 remote 的已校验输入。
type RemoteCreateInput struct {
	Name          string
	BackendType   string
	Config        map[string]string
	Encrypted     bool
	AgePassphrase *string
}

// CreateRemote 创建 backup_remotes 行并重写 rclone.conf。
func (s *Service) CreateRemote(ctx context.Context, userID string, in RemoteCreateInput) (*RemoteOut, error) {
	if _, ok := AllowedBackendFields[in.BackendType]; !ok && in.BackendType != "crypt" {
		return nil, apiErr(http.StatusBadRequest, "unsupported backend_type: "+in.BackendType)
	}
	if in.BackendType == "s3" || in.BackendType == "b2" {
		if strings.TrimSpace(in.Config["bucket"]) == "" {
			return nil, apiErr(http.StatusBadRequest, "bucket is required for s3/b2 backends")
		}
	}
	var existing int
	if err := s.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_remotes WHERE user_id = ? AND name = ?`,
		userID, in.Name).Scan(&existing); err != nil {
		return nil, s.internalErr("check remote name", err)
	}
	if existing > 0 {
		return nil, apiErr(http.StatusConflict, "remote name exists")
	}
	_, sensitive := SplitConfig(in.BackendType, in.Config)
	secrets := map[string]string{}
	for k, v := range sensitive {
		if strings.TrimSpace(v) != "" {
			secrets[k] = strings.TrimSpace(v)
		}
	}
	if in.Encrypted {
		passphrase := ""
		if in.AgePassphrase != nil {
			passphrase = strings.TrimSpace(*in.AgePassphrase)
		}
		if passphrase == "" {
			return nil, apiErr(http.StatusBadRequest, "age_passphrase is required when encrypted=True")
		}
		secrets[AgePassphraseKey] = passphrase
	}
	summary := SanitizeConfigSummary(in.BackendType, in.Config)
	summaryText, err := marshalConfigSummary(summary, secrets)
	if err != nil {
		return nil, s.internalErr("marshal remote summary", err)
	}
	nowText := s.nowText()
	var created *Remote
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO backup_remotes
			(user_id, name, backend_type, encrypted, config_summary, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			userID, in.Name, in.BackendType, boolInt(in.Encrypted), summaryText, nowText, nowText)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_remote_create",
			map[string]any{"remoteId": id, "name": in.Name, "backend": in.BackendType}, s.Now()); err != nil {
			return err
		}
		created = &Remote{
			ID: id, UserID: userID, Name: in.Name, BackendType: in.BackendType,
			Encrypted: in.Encrypted, ConfigSummary: summaryText, CreatedAt: nowText, UpdatedAt: nowText,
		}
		return nil
	})
	if err != nil {
		return nil, s.internalErr("create remote", err)
	}
	if err := s.rclone.RewriteFromDB(ctx, s.st, userID); err != nil {
		return nil, s.internalErr("rewrite rclone config", err)
	}
	out := s.buildRemoteOut(created)
	return &out, nil
}

// RemoteUpdateInput 是 PATCH remote 的输入（nil 表示缺省或显式 null，不修改）。
type RemoteUpdateInput struct {
	Config        *map[string]string
	AgePassphrase *string
	Encrypted     *bool
}

// UpdateRemote 部分更新 remote 并保证加密开关与 passphrase 一致。
func (s *Service) UpdateRemote(ctx context.Context, userID string, id int64, in RemoteUpdateInput) (*RemoteOut, error) {
	now := s.Now()
	nowText := store.FormatTime(now)
	var updated *Remote
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := scanRemoteRow(tx.QueryRowContext(ctx, `SELECT `+remoteSelectCols+` FROM backup_remotes WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) || (row != nil && row.UserID != userID) {
			return apiErr(http.StatusNotFound, "remote not found")
		}
		if err != nil {
			return err
		}
		cfg, secrets := parseConfigSummary(row.ConfigSummary)
		if in.Config != nil {
			nonSensitive, sensitive := SplitConfig(row.BackendType, *in.Config)
			maps.Copy(cfg, nonSensitive)
			for k, v := range sensitive {
				if strings.TrimSpace(v) != "" {
					secrets[k] = strings.TrimSpace(v)
				}
			}
		}
		if in.AgePassphrase != nil {
			passphrase := strings.TrimSpace(*in.AgePassphrase)
			if passphrase != "" {
				secrets[AgePassphraseKey] = passphrase
			} else {
				delete(secrets, AgePassphraseKey)
			}
		}
		newEncrypted := row.Encrypted
		if in.Encrypted != nil {
			will := *in.Encrypted
			if will && strings.TrimSpace(secrets[AgePassphraseKey]) == "" {
				return apiErr(http.StatusBadRequest, "age_passphrase is required when encrypted=True")
			}
			newEncrypted = will
		}
		newSummary, err := marshalConfigSummary(SanitizeConfigSummary(row.BackendType, stringMapFromAny(cfg)), secrets)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE backup_remotes SET config_summary = ?, encrypted = ?, updated_at = ? WHERE id = ?`,
			newSummary, boolInt(newEncrypted), nowText, id); err != nil {
			return err
		}
		if err := store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_remote_update",
			map[string]any{"remoteId": id}, now); err != nil {
			return err
		}
		row.ConfigSummary = newSummary
		row.Encrypted = newEncrypted
		row.UpdatedAt = nowText
		updated = row
		return nil
	})
	if err != nil {
		return nil, s.internalErr("update remote", err)
	}
	if err := s.rclone.RewriteFromDB(ctx, s.st, userID); err != nil {
		return nil, s.internalErr("rewrite rclone config", err)
	}
	out := s.buildRemoteOut(updated)
	return &out, nil
}

// stringMapFromAny 把已清洗的 config map 转回 map[string]string 供 SanitizeConfigSummary 使用。
func stringMapFromAny(cfg map[string]any) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		if v == nil {
			continue
		}
		out[k] = fmt.Sprint(v)
	}
	return out
}

// DeleteRemote 删除 remote；被 schedule 引用时 409。
func (s *Service) DeleteRemote(ctx context.Context, userID string, id int64) error {
	now := s.Now()
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := scanRemoteRow(tx.QueryRowContext(ctx, `SELECT `+remoteSelectCols+` FROM backup_remotes WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return apiErr(http.StatusNotFound, "remote not found")
		}
		if err != nil {
			return err
		}
		if row.UserID != userID {
			return apiErr(http.StatusNotFound, "remote not found")
		}
		var bound int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_schedule_remotes WHERE remote_id = ?`, id).Scan(&bound); err != nil {
			return err
		}
		if bound > 0 {
			return apiErr(http.StatusConflict, "remote is referenced by schedule(s); detach them first")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM backup_remotes WHERE id = ?`, id); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_remote_delete",
			map[string]any{"remoteId": id, "name": row.Name}, now)
	})
	if err != nil {
		return s.internalErr("delete remote", err)
	}
	return s.rclone.RewriteFromDB(ctx, s.st, userID)
}

// RemoteRevealOut 是 reveal 响应。
type RemoteRevealOut struct {
	ID            int64             `json:"id"`
	Name          string            `json:"name"`
	BackendType   string            `json:"backend_type"`
	Encrypted     bool              `json:"encrypted"`
	Config        map[string]string `json:"config"`
	AgePassphrase string            `json:"age_passphrase"`
}

// RevealRemote 返回 remote 的明文配置（敏感字段从 _secrets 还原；只 admin 自己可见）。
func (s *Service) RevealRemote(ctx context.Context, userID string, id int64) (*RemoteRevealOut, error) {
	row, err := s.remoteByID(ctx, s.st.DB(), id)
	if err != nil {
		return nil, s.internalErr("reveal remote", err)
	}
	if row == nil || row.UserID != userID {
		return nil, apiErr(http.StatusNotFound, "remote not found")
	}
	cfg, secrets := parseConfigSummary(row.ConfigSummary)
	outConfig := map[string]string{}
	for k, v := range cfg {
		if strings.HasPrefix(k, "_") || SensitiveFields[k] {
			continue
		}
		outConfig[k] = pyStr(v)
	}
	age := ""
	for k, stored := range secrets {
		if k == AgePassphraseKey {
			age = stored
			continue
		}
		revealed := s.rclone.RevealPassword(ctx, stored)
		if revealed != "" && revealed != stored {
			outConfig[k] = revealed
		} else {
			outConfig[k] = stored
		}
	}
	now := s.Now()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_remote_reveal",
			map[string]any{"remoteId": id, "name": row.Name}, now)
	})
	if err != nil {
		return nil, s.internalErr("reveal audit", err)
	}
	return &RemoteRevealOut{
		ID: row.ID, Name: row.Name, BackendType: row.BackendType,
		Encrypted: row.Encrypted, Config: outConfig, AgePassphrase: age,
	}, nil
}

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		return pyjson.FloatRepr(x)
	case float32:
		return pyjson.FloatRepr(float64(x))
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return pyjson.NumberString(x)
	default:
		return fmt.Sprint(x)
	}
}

// RemoteTestOut 是 test remote 响应。
type RemoteTestOut struct {
	OK      bool      `json:"ok"`
	Error   *string   `json:"error"`
	Listing *[]string `json:"listing"`
}

// TestRemote 重写 conf 后跑 rclone lsd 探活并记录结果。
func (s *Service) TestRemote(ctx context.Context, userID string, id int64) (*RemoteTestOut, error) {
	row, err := s.remoteByID(ctx, s.st.DB(), id)
	if err != nil {
		return nil, s.internalErr("load remote", err)
	}
	if row == nil || row.UserID != userID {
		return nil, apiErr(http.StatusNotFound, "remote not found")
	}
	if err := s.rclone.RewriteFromDB(ctx, s.st, userID); err != nil {
		return nil, s.internalErr("rewrite rclone config", err)
	}
	if refreshed, err := s.remoteByID(ctx, s.st.DB(), id); err == nil && refreshed != nil {
		row = refreshed
	}
	path := strings.TrimRight(RemoteRoot(row), "/")
	ok, testErr, listing := s.rclone.TestPath(ctx, path)
	if !ok && testErr != nil && strings.Contains(*testErr, "SignatureDoesNotMatch") {
		hints := []string{
			"签名不匹配,常见原因:",
			"1) ⚠️ R2 token 没有该 bucket 权限时也会返回 SignatureDoesNotMatch(不是 AccessDenied)— 检查 token 是否授权了你填的 bucket",
			"2) Secret Access Key 复制时尾部带了空格/换行 — 重新填一次",
			"3) Region 配置错误 — Cloudflare R2 应填 'auto' 或留空",
			"4) Bucket 名称错误 — 检查是否多了空格 / 拼错",
		}
		combined := strings.Join(hints, "\n") + "\n\n--- rclone log ---\n" + *testErr
		testErr = &combined
	}
	nowText := s.nowText()
	if _, err := s.st.DB().ExecContext(ctx, `UPDATE backup_remotes SET last_test_at = ?, last_test_ok = ?, last_test_error = ? WHERE id = ?`,
		nowText, boolInt(ok), nullableStringPtr(testErr), id); err != nil {
		return nil, s.internalErr("update remote test", err)
	}
	out := &RemoteTestOut{OK: ok}
	if !ok {
		out.Error = testErr
	} else {
		out.Listing = &listing
	}
	return out, nil
}

// ReadRcloneConfig 重写并返回当前用户的 rclone.conf 文本，写审计。
func (s *Service) ReadRcloneConfig(ctx context.Context, userID string) (string, error) {
	if err := s.rclone.RewriteFromDB(ctx, s.st, userID); err != nil {
		return "", s.internalErr("rewrite rclone config", err)
	}
	text, err := s.rclone.ReadText()
	if err != nil {
		return "", s.internalErr("read rclone config", err)
	}
	size := utf8.RuneCountInString(text)
	now := s.Now()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_rclone_config_download",
			map[string]any{"size": size}, now)
	})
	if err != nil {
		return "", s.internalErr("rclone config audit", err)
	}
	return text, nil
}

func nullableStringPtr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
