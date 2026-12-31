package main

import (
	"io"
	"log/slog"

	"github.com/fishdivinity/beehive/internal/loggingring"
)

// newBaseLogger 创建同时写 stdout 与进程内日志环的日志器。
// LevelVar 在配置加载后由 LOG_LEVEL 设置，两条输出路径共用同一阈值。
func newBaseLogger(w io.Writer, ring *loggingring.Ring, level *slog.LevelVar) *slog.Logger {
	return slog.New(loggingring.NewHandler(
		slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}), ring))
}
