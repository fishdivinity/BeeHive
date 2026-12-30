// Package pathutil 提供跨领域共用的路径辅助函数。
package pathutil

import (
	"os"
	"path/filepath"
)

// ExpandHome 展开开头的家目录简写："~"、"~/…" 或 `~\…`。
// 不匹配这些形式的输入原样返回；家目录查询失败时输入同样
// 保持原样。输入不会被去除空白；接受带空白配置值的调用方
// 应在调用前自行 trim。
func ExpandHome(raw string) string {
	switch {
	case raw == "~":
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	case len(raw) >= 2 && (raw[:2] == "~/" || raw[:2] == `~\`):
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}
