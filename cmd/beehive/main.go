// Command beehive 是 BeeHive 的主进程：加载配置、初始化存储、组装路由、开始监听，并在收到退出信号后优雅关闭。
//
// 启动顺序有几点要求：配置校验先于监听，配置不安全时直接拒绝启动；存储先于路由，
// 因为就绪探针在启动阶段就会访问存储；路由完成契约自检后再监听，有契约端点漏注册时不启动。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/app"
	"github.com/fishdivinity/beehive/internal/bootstrapadmin"
	"github.com/fishdivinity/beehive/internal/buildinfo"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/instance"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/routers"
	"github.com/fishdivinity/beehive/internal/store"
)

// 构建期注入，见 Makefile 与 Dockerfile 的 -ldflags；未注入时使用
// internal/buildinfo/VERSION 中的默认版本。
var (
	version   = ""
	commit    = "none"
	buildTime = ""
)

// closeTimeout 是退出时关部件与关服务器共用的上限。
const closeTimeout = 10 * time.Second

func main() {
	opts, err := parseCLI(os.Args[1:])
	if err != nil {
		writeUsage(os.Stderr)
		os.Exit(2)
	}
	if opts.help {
		writeUsage(os.Stdout)
		return
	}

	if version == "" {
		version = buildinfo.DefaultVersion()
	}
	info := buildinfo.Collect(version, commit, buildTime)
	if opts.showVersion || opts.showVersionJSON {
		if opts.showVersionJSON {
			err = buildinfo.WriteJSON(os.Stdout, info)
		} else {
			err = buildinfo.WriteText(os.Stdout, info)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "输出构建信息失败：%v\n", err)
			os.Exit(1)
		}
		return
	}

	ring := loggingring.Install(loggingring.DefaultCapacity)
	// LOG_LEVEL 要等配置（含 .env）加载后才确定，用 LevelVar 让日志器在加载后切换阈值，
	// stdout 与 ring 共用同一个 handler，因此两边阈值天然一致。
	level := new(slog.LevelVar)
	baseLogger := newBaseLogger(os.Stdout, ring, level)
	// 未显式注入 logger 的组件会回退到 slog.Default；让它同样受 LOG_LEVEL 与 ring 约束。
	slog.SetDefault(baseLogger)
	logger := loggingring.Named(baseLogger, loggingring.NameMain)
	if err := run(opts.listen, level, logger, info); err != nil {
		logger.Error("进程退出", "error", err)
		os.Exit(1)
	}
}

func run(listen string, level *slog.LevelVar, logger *slog.Logger, info buildinfo.Info) (err error) {
	cfg, err := config.Load(".")
	if err != nil {
		return fmt.Errorf("加载配置：%w", err)
	}
	logLevel, err := config.ParseLogLevel(cfg.LogLevel)
	if err != nil {
		return err
	}
	level.Set(logLevel)
	dbPath, err := cfg.DatabasePath()
	if err != nil {
		return fmt.Errorf("数据库配置：%w", err)
	}
	// 单实例锁按本地数据目录生效：DATA_DIR 已设置时锁在数据目录，否则锁在 SQLite 文件旁。
	// 必须在写 JWT 密钥、打开数据库、跑迁移和启动后台任务之前拿到锁。
	lockDir := strings.TrimSpace(os.Getenv(config.EnvDataDir))
	if lockDir == "" {
		lockDir = filepath.Dir(dbPath)
	}
	instanceLock, err := instance.Acquire(lockDir)
	if err != nil {
		return fmt.Errorf("获取单实例锁：%w", err)
	}
	defer func() { err = errors.Join(err, instanceLock.Close()) }()
	generated, err := config.EnsureJWTSecret(cfg, config.DataDir())
	if err != nil {
		return fmt.Errorf("初始化 JWT_SECRET：%w", err)
	}
	if generated {
		logger.Warn("JWT 密钥文件已初始化并写入数据目录 .jwt_secret；请随数据卷一并备份，勿手动编辑")
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("配置不安全：%w", err)
	}

	// 存储先起：路由里的就绪探针要拿它的句柄，迁移没过就不该有对外服务。
	storage := app.NewStorage(dbPath)
	group, err := app.Start(context.Background(), storage)
	if err != nil {
		return fmt.Errorf("启动存储：%w", err)
	}
	// 关闭必须逆序发生：先让 Fiber 停止接客，再关数据库。放在 defer 里保证
	// 组装失败、监听失败、正常退出三条路径都关得上。
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		err = errors.Join(err, group.Close(closeCtx))
	}()

	// 首个管理员初始化与上游 ensure_admin() 同位：在路由/监听前、存储迁移后。
	// 失败只记日志，不阻断启动（上游对 bootstrap_admin 异常也是记录后继续）；
	// 哈希与 token 从不记录；自动生成的明文密码只在本次创建时向 stdout 输出一次。
	adminResult, adminErr := bootstrapadmin.EnsureAdmin(context.Background(), storage.Store(), bootstrapadmin.Options{})
	switch {
	case adminErr != nil:
		logger.Error("初始管理员初始化失败", "status", string(adminResult.Status), "error", adminErr)
	case adminResult.Created:
		logger.Info("已创建初始管理员", "email", adminResult.Email, "source", adminResult.Source)
		if adminResult.GeneratedPassword != "" {
			if writeErr := writeInitialAdminCredentials(os.Stdout, adminResult.Email, adminResult.GeneratedPassword, adminResult.PasswordFile); writeErr != nil {
				logger.Error("输出初始管理员凭证失败", "error", writeErr)
			}
		}
	case adminResult.Status == bootstrapadmin.StatusSkippedExisting && adminResult.EnvConfigured:
		logger.Info("已有用户，忽略 BOOTSTRAP_ADMIN_EMAIL/PASSWORD")
	}

	metrics := httpx.NewMetrics()
	versionPolicy := routers.LoadVersionPolicy()
	var runtime routers.Runtime
	server, registrar, err := routers.Build(routers.Options{
		Config:    cfg,
		Store:     storage.Store(),
		OnRuntime: func(rt routers.Runtime) { runtime = rt },
		Deps: httpx.Deps{
			Logger:       logger,
			AccessLogger: loggingring.Named(logger, loggingring.NameAccess),
			ErrorLogger:  loggingring.Named(logger, loggingring.NameErrors),
			Metrics:      metrics,
			CORS: httpx.CORSConfig{
				AllowedOrigins: cfg.CorsOrigins,
				AllowAll:       cfg.HasWildcardCORS(),
			},
		},
		Probes: routers.Probes{
			Config:        cfg,
			Metrics:       metrics,
			Logger:        logger,
			Ready:         storage.Ping,
			VersionPolicy: versionPolicy,
			Version: routers.Version{
				Name:      cfg.AppName,
				Version:   version,
				Commit:    commit,
				BuildTime: buildTime,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("组装路由：%w", err)
	}
	// GC 循环与后台调度由 Build 构造、在此启动；defer 逆序保证先停后台任务，
	// 再关 GC 与数据库。附件 GC 在存储启动后构建，仍早于开始监听。
	if runtime.GCLoop != nil {
		gcGroup, gcErr := app.Start(context.Background(), runtime.GCLoop)
		if gcErr != nil {
			return fmt.Errorf("启动附件 GC：%w", gcErr)
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
			defer cancel()
			err = errors.Join(err, gcGroup.Close(closeCtx))
		}()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	if runtime.RAG != nil {
		runtime.RAG.StartBackground(bgCtx)
	}
	if runtime.Admin != nil {
		runtime.Admin.StartSchedulers()
		defer runtime.Admin.StopSchedulers()
	}
	if runtime.MCP != nil {
		stopMCP := runtime.MCP.StartSchedulers(bgCtx)
		defer stopMCP()
	}

	payloadInfo := payload.CurrentInfo()
	logger.Info("启动",
		"app", cfg.AppName,
		"env", cfg.AppEnv,
		"version", version,
		"commit", commit,
		"build_time", buildTime,
		"go_version", info.GoVersion,
		"schema_version", store.SchemaVersion(),
		"payload_mode", payloadInfo.Mode,
		"payload_envelope_version", payloadInfo.EnvelopeVersion,
		"listen", listen,
		"data_dir", config.DataDir(),
		"database", dbPath,
		"prefix", cfg.APIPrefixOrDefault(),
		"pending_by_group", fmt.Sprint(registrar.Pending()),
	)

	// Listen 会阻塞，因此放到独立 goroutine，主流程用信号或监听失败来决定何时退出。
	listenErr := make(chan error, 1)
	go func() {
		// 启动横幅与监听选项在 v3 里归 ListenConfig：进程自己打印一行结构化日志更省事。
		if err := server.Listen(listen, fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
			listenErr <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-listenErr:
		return fmt.Errorf("监听失败：%w", err)
	case sig := <-stop:
		logger.Info("收到退出信号", "signal", sig.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := server.ShutdownWithContext(ctx); err != nil {
		return fmt.Errorf("优雅退出：%w", err)
	}
	logger.Info("已停止")
	return nil
}
