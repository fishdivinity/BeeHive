package config

import (
	"fmt"
	"log/slog"
	"strings"
)

// ParseLogLevel 把 LOG_LEVEL 的取值转换成 slog 级别。
//
// 同时用于 stdout 与进程内日志环形缓冲区，二者共用同一阈值；空值按默认 info 处理，
// 方便测试里直接构造零值 Config。
func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("LOG_LEVEL 不支持 %q（可选 debug、info、warn、error）", raw)
	}
}
