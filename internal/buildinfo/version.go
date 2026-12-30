package buildinfo

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var defaultVersion string

// DefaultVersion 返回未注入构建版本时使用的版本号。
func DefaultVersion() string {
	return strings.TrimSpace(defaultVersion)
}
