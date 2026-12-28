// Command beehive 是 BeeHive 的主进程：加载配置、初始化存储、组装路由、开始监听，并在收到退出信号后优雅关闭。
//
// 启动顺序有几点要求：配置校验先于监听，配置不安全时直接拒绝启动；存储先于路由，
// 因为就绪探针在启动阶段就会访问存储；路由完成契约自检后再监听，有契约端点漏注册时不启动。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/app"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/bootstrapadmin"
	"github.com/fishdivinity/beehive/internal/buildinfo"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/routers"
	"github.com/fishdivinity/beehive/internal/store"
)

// 构建期注入，见 Makefile 与 Dockerfile 的 -ldflags。
var (
	version   = "dev"
	commit    = "none"
	buildTime = ""
)

// closeTimeout 是退出时关部件与关服务器共用的上限。
const closeTimeout = 10 * time.Second

func main() {
	listen := flag.String("listen", ":8080", "监听地址")
	showVersion := flag.Bool("version", false, "打印版本与构建信息后退出")
	showVersionJSON := flag.Bool("version-json", false, "以 JSON 打印版本与构建信息后退出")
	flag.Parse()

	info := buildinfo.Collect(version, commit, buildTime)
	if *showVersion || *showVersionJSON {
		var err error
		if *showVersionJSON {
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
	baseLogger := slog.New(loggingring.NewHandler(
		slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}), ring))
	logger := loggingring.Named(baseLogger, loggingring.NameMain)
	if err := run(*listen, logger, info); err != nil {
		logger.Error("进程退出", "error", err)
		os.Exit(1)
	}
}

func run(listen string, logger *slog.Logger, info buildinfo.Info) (err error) {
	cfg, err := config.Load(".")
	if err != nil {
		return fmt.Errorf("加载配置：%w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("配置不安全：%w", err)
	}
	dbPath, err := cfg.DatabasePath()
	if err != nil {
		return fmt.Errorf("数据库配置：%w", err)
	}

	// 存储先起：路由里的就绪探针要拿它的句柄，迁移没过就不该有对外服务。
	storage := app.NewStorage(dbPath)
	gcLoop := attach.NewGCLoopWithProvider(storage,
		attach.WithGCLoopLogger(loggingring.Named(logger, loggingring.NameAttachments)))
	group, err := app.Start(context.Background(), storage, gcLoop)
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
	// 不记录密码、哈希或 token，只记录创建结果与落盘路径。
	adminResult, adminErr := bootstrapadmin.EnsureAdmin(context.Background(), storage.Store(), bootstrapadmin.Options{})
	switch {
	case adminErr != nil:
		logger.Error("初始管理员初始化失败", "status", string(adminResult.Status), "error", adminErr)
	case adminResult.Created:
		logger.Info("已创建初始管理员", "email", adminResult.Email, "source", adminResult.Source)
		if adminResult.PasswordFile != "" {
			logger.Warn("初始管理员凭证已写入文件（仅本次创建；读取后请立即登录改密并删除该文件）", "path", adminResult.PasswordFile)
		}
	case adminResult.Status == bootstrapadmin.StatusSkippedExisting && adminResult.EnvConfigured:
		logger.Info("已有用户，忽略 BOOTSTRAP_ADMIN_EMAIL/PASSWORD")
	}

	metrics := httpx.NewMetrics()
	versionPolicy := routers.LoadVersionPolicy()
	authService, err := routers.NewAuth(cfg, storage.Store(), routers.AuthOptions{
		Logger:        loggingring.Named(logger, loggingring.NameAuth),
		VersionPolicy: versionPolicy,
	})
	if err != nil {
		return fmt.Errorf("构造认证服务：%w", err)
	}
	hub := routers.NewWSHub(metrics)
	rateProxy := rates.NewProxy(storage.Store(),
		rates.WithProxyTTL(time.Duration(cfg.ExchangeRateCacheTTLHours)*time.Hour),
		rates.WithProxyUpstream(cfg.ExchangeRateUpstream))
	writeService, err := routers.NewWrite(authService, hub, routers.WithWriteRateLookup(rateProxy))
	if err != nil {
		return fmt.Errorf("构造写路径服务：%w", err)
	}
	ragService, err := ragdocs.FromConfig(cfg, time.Now, loggingring.Named(logger, loggingring.NameDocsRefresh))
	if err != nil {
		return fmt.Errorf("构造 RAG 索引服务：%w", err)
	}
	adminService, err := routers.NewAdmin(authService, hub,
		routers.WithAdminLogger(loggingring.Named(logger, loggingring.NameAdmin)),
		routers.WithAdminRAG(ragService))
	if err != nil {
		return fmt.Errorf("构造管理服务：%w", err)
	}
	var mcpService *routers.MCP
	server, registrar, err := routers.Build(routers.Options{
		OnMCP:  func(m *routers.MCP) { mcpService = m },
		Config: cfg,
		Auth:   authService,
		Read:   read.New(storage.Store()),
		Write:  writeService,
		Admin:  adminService,
		RAG:    ragService,
		WSHub:  hub,
		ExchangeRates: func(ctx context.Context, base string) (any, error) {
			return rateProxy.GetExchangeRates(ctx, base)
		},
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
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	ragService.StartBackground(bgCtx)
	adminService.StartSchedulers()
	defer adminService.StopSchedulers()
	if mcpService != nil {
		stopMCP := mcpService.StartSchedulers(bgCtx)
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
