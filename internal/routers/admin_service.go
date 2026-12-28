package routers

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/backup"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/loggingring"
)

// AdminOptions 允许 main 或测试注入时钟、日志 ring、RAG 服务与日志器。
type AdminOptions struct {
	Now              func() time.Time
	Ring             *loggingring.Ring
	RAG              admin.RAGService
	Logger           *slog.Logger
	BackupRclone     backup.RcloneClient
	OnLedgerRestored func(ledgerID string)
}

// AdminOption 是 NewAdmin 的可选参数。
type AdminOption func(*AdminOptions)

// WithAdminClock 注入时钟。
func WithAdminClock(now func() time.Time) AdminOption {
	return func(o *AdminOptions) { o.Now = now }
}

// WithAdminRing 注入日志 ring（nil 表示使用进程级 ring）。
func WithAdminRing(ring *loggingring.Ring) AdminOption {
	return func(o *AdminOptions) { o.Ring = ring }
}

// WithAdminRAG 注入 RAG 服务。
func WithAdminRAG(rag admin.RAGService) AdminOption {
	return func(o *AdminOptions) { o.RAG = rag }
}

// WithAdminLogger 注入管理域日志器（默认从认证日志器派生 src.routers.admin）。
func WithAdminLogger(logger *slog.Logger) AdminOption {
	return func(o *AdminOptions) { o.Logger = logger }
}

// WithAdminBackupRclone 注入备份域的 rclone 客户端（测试 fake；nil 使用真实实现）。
func WithAdminBackupRclone(client backup.RcloneClient) AdminOption {
	return func(o *AdminOptions) { o.BackupRclone = client }
}

// WithAdminLedgerRestored 注入 restore 提交后的回调，用于失效 /sync/full 快照缓存。
func WithAdminLedgerRestored(fn func(ledgerID string)) AdminOption {
	return func(o *AdminOptions) { o.OnLedgerRestored = fn }
}

// Admin 是 Admin 运维（非 backup 管理域）路由服务。
type Admin struct {
	auth   *Auth
	hub    *WSHub
	svc    *admin.Service
	backup *backup.Service
	opts   AdminOptions
}

// NewAdmin 构造 admin 路由服务。hub 可为 nil。
func NewAdmin(a *Auth, hub *WSHub, opts ...AdminOption) (*Admin, error) {
	if a == nil {
		return nil, fmt.Errorf("admin 路由缺少认证服务")
	}
	if a.st == nil {
		return nil, fmt.Errorf("admin 路由缺少存储")
	}
	if a.cfg == nil {
		return nil, fmt.Errorf("admin 路由缺少配置")
	}
	settings := AdminOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&settings)
		}
	}
	if settings.Now == nil {
		settings.Now = a.now
	}
	if settings.Ring == nil {
		settings.Ring = loggingring.Get()
	}
	if settings.Logger == nil {
		settings.Logger = loggingring.Named(a.logger, loggingring.NameAdmin)
	}
	var notifier admin.Notifier
	if hub != nil {
		notifier = hub
	}
	svc, err := admin.New(a.st, a.cfg, admin.Options{
		Now:              settings.Now,
		Ring:             settings.Ring,
		Hub:              notifier,
		RAG:              settings.RAG,
		Logger:           settings.Logger,
		CleanupLogger:    loggingring.Named(settings.Logger, loggingring.NameDataCleanup),
		OnLedgerRestored: settings.OnLedgerRestored,
	})
	if err != nil {
		return nil, err
	}
	var backupNotifier backup.Notifier
	if hub != nil {
		backupNotifier = hub
	}
	backupOpts := []func(*backup.Options){
		backup.WithNow(settings.Now),
		backup.WithHub(backupNotifier),
		backup.WithLogger(loggingring.Named(settings.Logger, loggingring.NameBackupRunner)),
	}
	if settings.BackupRclone != nil {
		backupOpts = append(backupOpts, backup.WithRclone(settings.BackupRclone))
	}
	backupSvc, err := backup.New(a.st, a.cfg, backupOpts...)
	if err != nil {
		return nil, err
	}
	return &Admin{auth: a, hub: hub, svc: svc, backup: backupSvc, opts: settings}, nil
}

// StartSchedulers 启动后台备份调度器（main 在监听前调用；测试默认不调用）。
func (s *Admin) StartSchedulers() {
	if s != nil && s.backup != nil {
		s.backup.Scheduler().Start()
	}
}

// AddLedgerRestoredHook 追加 restore 提交后的回调，用于失效 /sync/full 快照缓存。
func (s *Admin) AddLedgerRestoredHook(fn func(ledgerID string)) {
	if s != nil && s.svc != nil {
		s.svc.AddLedgerRestoredHook(fn)
	}
}

// StopSchedulers 停止调度循环；不等待在飞备份/恢复（与上游一致）。
func (s *Admin) StopSchedulers() {
	if s != nil && s.backup != nil {
		s.backup.Scheduler().Stop()
	}
}

func contractEndpoint(id string) (contract.Endpoint, bool) {
	for _, endpoint := range contract.Endpoints {
		if endpoint.ID == id {
			return endpoint, true
		}
	}
	return contract.Endpoint{}, false
}

// Register 注册 21 条管理端点与 18 条备份管理端点。
// 每条端点的 scope 谓词直接来自契约端点表，逐字对齐四档矩阵。
func (s *Admin) Register(reg *Registrar) error {
	if reg == nil {
		return errors.New("admin 路由缺少 Registrar")
	}
	handlers := []struct {
		id      string
		handler fiber.Handler
	}{
		{"GET /api/v1/admin/users", s.listUsers},
		{"PATCH /api/v1/admin/users/{user_id}", s.patchUser},
		{"POST /api/v1/admin/users/{user_id}/password", s.changeUserPassword},
		{"DELETE /api/v1/admin/users/{user_id}", s.deleteUser},
		{"POST /api/v1/admin/users", s.createUser},
		{"GET /api/v1/admin/overview", s.overview},
		{"GET /api/v1/admin/data-cleanup/scan", s.dataCleanupScan},
		{"POST /api/v1/admin/data-cleanup/clean", s.dataCleanupClean},
		{"GET /api/v1/admin/health", s.health},
		{"GET /api/v1/admin/rag/status", s.ragStatus},
		{"POST /api/v1/admin/rag/refresh", s.ragRefresh},
		{"GET /api/v1/admin/devices/online", s.onlineDevices},
		{"GET /api/v1/admin/devices", s.listDevices},
		{"GET /api/v1/admin/sync/errors", s.syncErrors},
		{"POST /api/v1/admin/backups/upload-db", s.uploadBackupDB},
		{"POST /api/v1/admin/backups/upload-snapshot", s.uploadBackupSnapshot},
		{"GET /api/v1/admin/backups/artifacts", s.listBackupArtifacts},
		{"POST /api/v1/admin/backups/create", s.createBackup},
		{"POST /api/v1/admin/backups/restore", s.restoreBackup},
		{"GET /api/v1/admin/logs", s.readLogs},
		{"GET /api/v1/admin/debug/snapshot/{ledger_external_id}", s.debugSnapshot},
		{"GET /api/v1/admin/backup/remotes", s.listBackupRemotes},
		{"POST /api/v1/admin/backup/remotes", s.createBackupRemote},
		{"PATCH /api/v1/admin/backup/remotes/{id}", s.updateBackupRemote},
		{"DELETE /api/v1/admin/backup/remotes/{id}", s.deleteBackupRemote},
		{"GET /api/v1/admin/backup/remotes/{id}/reveal", s.revealBackupRemote},
		{"POST /api/v1/admin/backup/remotes/{id}/test", s.testBackupRemote},
		{"GET /api/v1/admin/backup/rclone-config", s.backupRcloneConfig},
		{"GET /api/v1/admin/backup/schedules", s.listBackupSchedules},
		{"POST /api/v1/admin/backup/schedules", s.createBackupSchedule},
		{"PATCH /api/v1/admin/backup/schedules/{id}", s.updateBackupSchedule},
		{"DELETE /api/v1/admin/backup/schedules/{id}", s.deleteBackupSchedule},
		{"POST /api/v1/admin/backup/schedules/{id}/run-now", s.runBackupScheduleNow},
		{"GET /api/v1/admin/backup/runs", s.listBackupRuns},
		{"GET /api/v1/admin/backup/runs/{id}", s.getBackupRun},
		{"POST /api/v1/admin/backup/runs/{id}/prepare-restore", s.prepareBackupRestore},
		{"GET /api/v1/admin/backup/restores", s.listBackupRestores},
		{"GET /api/v1/admin/backup/restores/{run_id}", s.getBackupRestore},
		{"DELETE /api/v1/admin/backup/restores/{run_id}", s.deleteBackupRestore},
	}
	for _, item := range handlers {
		endpoint, ok := contractEndpoint(item.id)
		if !ok {
			return fmt.Errorf("admin 端点 %s 不在契约端点表里", item.id)
		}
		expr, err := contract.ParseScope(endpoint.Scope)
		if err != nil {
			return fmt.Errorf("端点 %s 的 scope：%w", item.id, err)
		}
		if err := reg.Handle(item.id, s.auth.protectedScope(expr, item.handler)); err != nil {
			return err
		}
	}
	return nil
}
