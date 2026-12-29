package routers

import (
	"errors"
	"log/slog"
	"sync"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/write"
)

// Import 是导入域的路由运行时：token 缓存生命周期、multipart 校验、
// SSE 进度/错误与后台写入入口的串联。
type Import struct {
	auth   *Auth
	hub    *WSHub
	engine *write.Engine
	cache  *importdata.TokenCache
	logger *slog.Logger
	scope  contract.ScopeExpr

	// tokenLocks 是按 token 哈希分片的固定锁表；锁数量不随导入次数增长。
	tokenLocks [importTokenLockShards]sync.Mutex
}

const importTokenLockShards = 64

// ImportOption 配置 Import 路由构造。
type ImportOption func(*Import)

// WithImportTokenCache 注入导入 token 缓存（测试/共享）。
func WithImportTokenCache(cache *importdata.TokenCache) ImportOption {
	return func(s *Import) {
		if cache != nil {
			s.cache = cache
		}
	}
}

// WithImportEngine 注入写引擎（测试/共享）。
func WithImportEngine(engine *write.Engine) ImportOption {
	return func(s *Import) {
		if engine != nil {
			s.engine = engine
		}
	}
}

// WithImportLogger 注入日志。
func WithImportLogger(logger *slog.Logger) ImportOption {
	return func(s *Import) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// NewImport 构造导入路由运行时。
func NewImport(a *Auth, hub *WSHub, engine *write.Engine, opts ...ImportOption) (*Import, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("导入路由缺少认证/存储依赖")
	}
	if engine == nil {
		return nil, errors.New("导入路由缺少写引擎")
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	scope, err := contract.ParseScope("any(web_write,app_write)")
	if err != nil {
		return nil, err
	}
	out := &Import{
		auth:   a,
		hub:    hub,
		engine: engine,
		cache:  importdata.NewTokenCache(a.now),
		logger: loggingring.Named(a.logger, "src.routers.import_data"),
		scope:  scope,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(out)
		}
	}
	return out, nil
}

// Register 注册导入域的 4 条契约端点。
func (s *Import) Register(r *Registrar) error {
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"POST /api/v1/import/upload", s.upload},
		{"POST /api/v1/import/{token}/preview", s.preview},
		{"POST /api/v1/import/{token}/execute", s.execute},
		{"DELETE /api/v1/import/{token}", s.cancel},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, s.auth.protectedScope(s.scope, entry.handler)); err != nil {
			return err
		}
	}
	return nil
}

// Cache 暴露 token 缓存（测试/诊断）。
func (s *Import) Cache() *importdata.TokenCache { return s.cache }

// importTokenShard 用 FNV-1a 把 token 映射到固定分片；同一 token 总落到同一锁。
func importTokenShard(token string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(token); i++ {
		h ^= uint32(token[i])
		h *= 16777619
	}
	return int(h % importTokenLockShards)
}

// lockToken 串行化同一 token 的 execute，使并发第二请求在首请求成功后
// 重新读取缓存得到 410，而不是重复执行。不同 token 哈希到同一分片时共享锁。
func (s *Import) lockToken(token string) func() {
	mu := &s.tokenLocks[importTokenShard(token)]
	mu.Lock()
	return mu.Unlock
}
