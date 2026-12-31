package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/netguard"
)

// 直接读的进程级变量：它们不属于配置结构体，但启动期就要用。
const (
	EnvDataDir = "DATA_DIR"
	EnvVersion = "APP_VERSION"
	// EnvMCPRecurringEnabled 是 MCP 周期规则调度器开关；默认值来自契约键表（contract.ConfigKeys）。
	EnvMCPRecurringEnabled = "MCP_RECURRING_ENABLED"
)

// Config 是启动期配置。
//
// env 标签既是取值键，也是与契约键表核对的对象（见 TestFieldsMatchContract）：
// 字段多了或少了都会让测试失败，所以这里不需要再抄一份键清单。
// 默认值不在本文件出现——唯一的来源是契约键表。
type Config struct {
	AppName                      string   `env:"APP_NAME"`
	AppEnv                       string   `env:"APP_ENV"`
	LogLevel                     string   `env:"LOG_LEVEL"`
	APIPrefix                    string   `env:"API_PREFIX"`
	WebStaticDir                 string   `env:"WEB_STATIC_DIR"`
	CloudTimezone                string   `env:"TZ"`
	ProjectPartnershipsEnabled   bool     `env:"PROJECT_PARTNERSHIPS_ENABLED"`
	DatabaseURL                  string   `env:"DATABASE_URL"`
	JWTSecret                    string   `env:"JWT_SECRET"`
	JWTAlgorithm                 string   `env:"JWT_ALGORITHM"`
	AccessTokenExpireMinutes     int64    `env:"ACCESS_TOKEN_EXPIRE_MINUTES"`
	RefreshTokenExpireDays       int64    `env:"REFRESH_TOKEN_EXPIRE_DAYS"`
	CorsOrigins                  []string `env:"CORS_ORIGINS"`
	RateLimitWindowSeconds       int64    `env:"RATE_LIMIT_WINDOW_SECONDS"`
	RateLimitMaxRequests         int64    `env:"RATE_LIMIT_MAX_REQUESTS"`
	BackupStorageDir             string   `env:"BACKUP_STORAGE_DIR"`
	BackupMaxUploadBytes         int64    `env:"BACKUP_MAX_UPLOAD_BYTES"`
	AttachmentStorageDir         string   `env:"ATTACHMENT_STORAGE_DIR"`
	AttachmentMaxUploadBytes     int64    `env:"ATTACHMENT_MAX_UPLOAD_BYTES"`
	RcloneConfigPath             string   `env:"RCLONE_CONFIG_PATH"`
	RcloneBinary                 string   `env:"RCLONE_BINARY"`
	BackupStagingDir             string   `env:"BACKUP_STAGING_DIR"`
	RestoreDir                   string   `env:"RESTORE_DIR"`
	BackupSchedulerEnabled       bool     `env:"BACKUP_SCHEDULER_ENABLED"`
	SchedulerTimezone            string   `env:"SCHEDULER_TIMEZONE"`
	DeviceOnlineWindowMinutes    int64    `env:"DEVICE_ONLINE_WINDOW_MINUTES"`
	AllowAppRWScopes             bool     `env:"ALLOW_APP_RW_SCOPES"`
	RegistrationEnabled          bool     `env:"REGISTRATION_ENABLED"`
	InviteShareOrigin            string   `env:"INVITE_SHARE_ORIGIN"`
	InviteRateLimitWindowSeconds int64    `env:"INVITE_RATE_LIMIT_WINDOW_SECONDS"`
	InviteRateLimitMaxRequests   int64    `env:"INVITE_RATE_LIMIT_MAX_REQUESTS"`
	InviteIPRateLimitMaxRequests int64    `env:"INVITE_IP_RATE_LIMIT_MAX_REQUESTS"`
	InviteLockoutWindowSeconds   int64    `env:"INVITE_LOCKOUT_WINDOW_SECONDS"`
	InviteLockoutMaxFailures     int64    `env:"INVITE_LOCKOUT_MAX_FAILURES"`
	InviteIPLockoutMaxFailures   int64    `env:"INVITE_IP_LOCKOUT_MAX_FAILURES"`
	InviteLockoutDurationSeconds int64    `env:"INVITE_LOCKOUT_DURATION_SECONDS"`
	StrictBaseChangeID           bool     `env:"STRICT_BASE_CHANGE_ID"`
	TOTPIssuerName               string   `env:"TOTP_ISSUER_NAME"`
	TOTPImageURL                 string   `env:"TOTP_IMAGE_URL"`
	EmbeddingBaseURL             string   `env:"EMBEDDING_BASE_URL"`
	EmbeddingAPIKey              string   `env:"EMBEDDING_API_KEY"`
	EmbeddingModel               string   `env:"EMBEDDING_MODEL"`
	EmbeddingTimeout             float64  `env:"EMBEDDING_TIMEOUT"`
	RAGIndexCacheDir             string   `env:"RAG_INDEX_CACHE_DIR"`
	RAGIndexSourceURL            string   `env:"RAG_INDEX_SOURCE_URL"`
	RAGIndexRefreshIntervalSec   int64    `env:"RAG_INDEX_REFRESH_INTERVAL_SECONDS"`
	RAGIndexRefreshTimeout       float64  `env:"RAG_INDEX_REFRESH_TIMEOUT"`
	AIHTTPVerifySSL              bool     `env:"AI_HTTP_VERIFY_SSL"`
	AIDomesticOnly               bool     `env:"AI_DOMESTIC_ONLY"`
	AIPrivateNetworkAllowlist    string   `env:"AI_PRIVATE_NETWORK_ALLOWLIST"`
	ExchangeRateProxyEnabled     bool     `env:"EXCHANGE_RATE_PROXY_ENABLED"`
	ExchangeRateCacheTTLHours    int64    `env:"EXCHANGE_RATE_CACHE_TTL_HOURS"`
	ExchangeRateUpstream         string   `env:"EXCHANGE_RATE_UPSTREAM"`
	MCPRecurringEnabled          bool     `env:"MCP_RECURRING_ENABLED"`
	HTTPReadTimeout              string   `env:"HTTP_READ_TIMEOUT"`
	HTTPWriteTimeout             string   `env:"HTTP_WRITE_TIMEOUT"`
	HTTPIdleTimeout              string   `env:"HTTP_IDLE_TIMEOUT"`
	HTTPUploadReadTimeout        string   `env:"HTTP_UPLOAD_READ_TIMEOUT"`
	HTTPStreamWriteTimeout       string   `env:"HTTP_STREAM_WRITE_TIMEOUT"`
	WSIdleTimeout                string   `env:"WS_IDLE_TIMEOUT"`
	HTTPMaxHeaderBytes           int64    `env:"HTTP_MAX_HEADER_BYTES"`
	HTTPMaxHeaderCount           int64    `env:"HTTP_MAX_HEADER_COUNT"`
	HTTPDefaultBodyLimitBytes    int64    `env:"HTTP_DEFAULT_BODY_LIMIT_BYTES"`
	HTTPAuthBodyLimitBytes       int64    `env:"HTTP_AUTH_BODY_LIMIT_BYTES"`
	WSMaxConnections             int64    `env:"WS_MAX_CONNECTIONS"`
	WSMaxConnectionsPerUser      int64    `env:"WS_MAX_CONNECTIONS_PER_USER"`
	WSSendQueueSize              int64    `env:"WS_SEND_QUEUE_SIZE"`
	WSSendQueueBytes             int64    `env:"WS_SEND_QUEUE_BYTES"`
}

// Load 合并配置：契约默认值 → .env → .env.local → 进程环境。后者覆盖前者。
//
// 目录不存在或文件缺失都不是错误：自部署场景里常常只给环境变量。
func Load(dir string) (*Config, error) {
	values := Defaults()
	for _, name := range []string{".env", ".env.local"} {
		fileValues, err := loadDotEnv(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("读取 %s：%w", name, err)
		}
		maps.Copy(values, fileValues)
	}
	cfg := &Config{}
	fields := reflect.ValueOf(cfg).Elem()
	types := fields.Type()
	for i := 0; i < types.NumField(); i++ {
		env := types.Field(i).Tag.Get("env")
		if env == "" {
			continue
		}
		// 进程环境优先于两层文件；两边都没有时用契约里的默认值。
		raw, ok := os.LookupEnv(env)
		if !ok {
			raw, ok = values[env]
		}
		if !ok {
			continue
		}
		if err := assign(fields.Field(i), raw); err != nil {
			return nil, fmt.Errorf("环境变量 %s=%q：%w", env, raw, err)
		}
	}
	return cfg, nil
}

// Defaults 从契约键表取默认值，返回 env 名到值的映射。
func Defaults() map[string]string {
	out := make(map[string]string, len(contract.ConfigKeys))
	for _, key := range contract.ConfigKeys {
		out[key.Env] = key.Default
	}
	return out
}

// APIPrefixOrDefault 返回去掉尾斜杠的 API 前缀。
func (c *Config) APIPrefixOrDefault() string {
	prefix := strings.TrimSpace(c.APIPrefix)
	if prefix == "" {
		return "/api/v1"
	}
	return strings.TrimSuffix(prefix, "/")
}

// IsDevelopment 判断是否开发环境：只有这一档允许弱密钥与通配来源。
func (c *Config) IsDevelopment() bool {
	return c.AppEnv == "development"
}

// HasWildcardCORS 判断来源列表里是否有通配项。
func (c *Config) HasWildcardCORS() bool {
	return slices.Contains(c.CorsOrigins, "*")
}

// IsDefaultJWTSecret 判断密钥是否仍是文档里的占位值。
func (c *Config) IsDefaultJWTSecret() bool {
	switch c.JWTSecret {
	case "change-me", "change-me-in-production", "change-me-in-production-at-least-32-bytes":
		return true
	default:
		return false
	}
}

// IsWeakJWTSecret 判断密钥长度不足 32 字节。
func (c *Config) IsWeakJWTSecret() bool {
	return len(c.JWTSecret) < 32
}

// Validate 在启动期拒绝不安全组合：非开发环境下用默认或过短的密钥、
// 或把跨域来源放开成通配，都直接拒绝启动而不是打警告。
func (c *Config) Validate() error {
	if err := c.validateTransport(); err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(c.ExchangeRateUpstream), "open.er-api.com") {
		return fmt.Errorf("EXCHANGE_RATE_UPSTREAM 不可指向 open.er-api.com")
	}
	if _, err := netguard.ParseAllowlist(c.AIPrivateNetworkAllowlist); err != nil {
		return fmt.Errorf("AI_PRIVATE_NETWORK_ALLOWLIST 无效：%w", err)
	}
	if c.IsDevelopment() {
		return nil
	}
	if c.IsDefaultJWTSecret() || c.IsWeakJWTSecret() {
		return fmt.Errorf("JWT_SECRET 仍是默认值或短于 32 字节")
	}
	if c.HasWildcardCORS() {
		return fmt.Errorf("CORS_ORIGINS 含通配项 *")
	}
	return nil
}

// DataDir 返回数据目录根。
func DataDir() string {
	if value := strings.TrimSpace(os.Getenv(EnvDataDir)); value != "" {
		return value
	}
	return "/data"
}

// assign 把一个字符串写进目标字段；类型不支持时直接报错，不静默忽略。
func assign(target reflect.Value, raw string) error {
	switch target.Kind() {
	case reflect.String:
		target.SetString(raw)
	case reflect.Bool:
		value, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(raw)))
		if err != nil {
			return fmt.Errorf("需要布尔值")
		}
		target.SetBool(value)
	case reflect.Int, reflect.Int64:
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return fmt.Errorf("需要整数")
		}
		target.SetInt(value)
	case reflect.Float64:
		value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return fmt.Errorf("需要数字")
		}
		target.SetFloat(value)
	case reflect.Slice:
		if target.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("只支持字符串切片")
		}
		items := []string{}
		for part := range strings.SplitSeq(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				items = append(items, trimmed)
			}
		}
		target.Set(reflect.ValueOf(items))
	case reflect.Invalid, reflect.Int8, reflect.Int16, reflect.Int32,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Complex64, reflect.Complex128,
		reflect.Array, reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Struct, reflect.UnsafePointer:
		return fmt.Errorf("不支持的类型 %s", target.Kind())
	default:
		return fmt.Errorf("不支持的类型 %s", target.Kind())
	}
	return nil
}
