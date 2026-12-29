package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// TransportOverrides 是 HTTP 传输层已解析的非空配置覆盖值；零值表示未设置。
type TransportOverrides struct {
	ReadTimeout        time.Duration
	WriteTimeout       time.Duration
	IdleTimeout        time.Duration
	UploadReadTimeout  time.Duration
	StreamWriteTimeout time.Duration
	MaxHeaderBytes     int64
	MaxHeaderCount     int64
	DefaultBodyLimit   int64
	AuthBodyLimit      int64
}

// WSHubOverrides 是 WebSocket 连接限额已解析的非空配置覆盖值；零值表示未设置。
type WSHubOverrides struct {
	MaxConnections        int64
	MaxConnectionsPerUser int64
	IdleTimeout           time.Duration
	SendQueueSize         int64
	SendQueueBytes        int64
}

// ParsePositiveDuration 接受 Go duration 字符串（如 "7s"、"1m30s"）或纯整数秒
// （如 "7"），并拒绝非法值与非正值。
func ParsePositiveDuration(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, fmt.Errorf("不能为空")
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds <= 0 {
			return 0, fmt.Errorf("必须为正数")
		}
		if seconds > math.MaxInt64/int64(time.Second) {
			return 0, fmt.Errorf("过大")
		}
		return time.Duration(seconds) * time.Second, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("需要 Go duration（如 7s）或整数秒")
	}
	if value <= 0 {
		return 0, fmt.Errorf("必须为正数")
	}
	return value, nil
}

func optionalDuration(raw string) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return 0
	}
	value, err := ParsePositiveDuration(raw)
	if err != nil {
		return 0
	}
	return value
}

// TransportOverrides 返回 HTTP 传输层覆盖值。空/非法字符串与零值表示未设置，
// 由装配层回退到 httpx 的环境/默认值；非法值由 Validate 在启动期拒绝。
func (c *Config) TransportOverrides() TransportOverrides {
	if c == nil {
		return TransportOverrides{}
	}
	return TransportOverrides{
		ReadTimeout:        optionalDuration(c.HTTPReadTimeout),
		WriteTimeout:       optionalDuration(c.HTTPWriteTimeout),
		IdleTimeout:        optionalDuration(c.HTTPIdleTimeout),
		UploadReadTimeout:  optionalDuration(c.HTTPUploadReadTimeout),
		StreamWriteTimeout: optionalDuration(c.HTTPStreamWriteTimeout),
		MaxHeaderBytes:     c.HTTPMaxHeaderBytes,
		MaxHeaderCount:     c.HTTPMaxHeaderCount,
		DefaultBodyLimit:   c.HTTPDefaultBodyLimitBytes,
		AuthBodyLimit:      c.HTTPAuthBodyLimitBytes,
	}
}

// WSHubOverrides 返回 WebSocket 连接限额覆盖值；零值表示未设置。
func (c *Config) WSHubOverrides() WSHubOverrides {
	if c == nil {
		return WSHubOverrides{}
	}
	return WSHubOverrides{
		MaxConnections:        c.WSMaxConnections,
		MaxConnectionsPerUser: c.WSMaxConnectionsPerUser,
		IdleTimeout:           optionalDuration(c.WSIdleTimeout),
		SendQueueSize:         c.WSSendQueueSize,
		SendQueueBytes:        c.WSSendQueueBytes,
	}
}

func (c *Config) validateTransport() error {
	durations := []struct {
		env string
		raw string
	}{
		{"HTTP_READ_TIMEOUT", c.HTTPReadTimeout},
		{"HTTP_WRITE_TIMEOUT", c.HTTPWriteTimeout},
		{"HTTP_IDLE_TIMEOUT", c.HTTPIdleTimeout},
		{"HTTP_UPLOAD_READ_TIMEOUT", c.HTTPUploadReadTimeout},
		{"HTTP_STREAM_WRITE_TIMEOUT", c.HTTPStreamWriteTimeout},
		{"WS_IDLE_TIMEOUT", c.WSIdleTimeout},
	}
	for _, item := range durations {
		if strings.TrimSpace(item.raw) == "" {
			continue
		}
		if _, err := ParsePositiveDuration(item.raw); err != nil {
			return fmt.Errorf("%s 无效：%w", item.env, err)
		}
	}
	numbers := []struct {
		env   string
		value int64
	}{
		{"HTTP_MAX_HEADER_BYTES", c.HTTPMaxHeaderBytes},
		{"HTTP_MAX_HEADER_COUNT", c.HTTPMaxHeaderCount},
		{"HTTP_DEFAULT_BODY_LIMIT_BYTES", c.HTTPDefaultBodyLimitBytes},
		{"HTTP_AUTH_BODY_LIMIT_BYTES", c.HTTPAuthBodyLimitBytes},
		{"WS_MAX_CONNECTIONS", c.WSMaxConnections},
		{"WS_MAX_CONNECTIONS_PER_USER", c.WSMaxConnectionsPerUser},
		{"WS_SEND_QUEUE_SIZE", c.WSSendQueueSize},
		{"WS_SEND_QUEUE_BYTES", c.WSSendQueueBytes},
	}
	for _, item := range numbers {
		if item.value < 0 {
			return fmt.Errorf("%s 不能为负数", item.env)
		}
		if item.value > int64(math.MaxInt) {
			return fmt.Errorf("%s 过大", item.env)
		}
	}
	return nil
}
