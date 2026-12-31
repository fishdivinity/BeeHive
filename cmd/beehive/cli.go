package main

import (
	"errors"
	"io"
	"strings"
)

// cliOptions 是一次启动解析出的命令行选项。
type cliOptions struct {
	listen          string
	showVersion     bool
	showVersionJSON bool
	help            bool
}

// errUsage 表示命令行包含未知选项或多余位置参数。
var errUsage = errors.New("命令行用法错误")

const usageText = `用法：beehive [选项]

不带选项时使用默认值启动服务。

选项：
  --listen <地址>     监听地址（默认 ":8080"）；也可写作 --listen=<地址>
  -v, --version       打印版本与构建信息后退出
      --version-json  以 JSON 打印版本与构建信息后退出
  -h, --help          显示本帮助并退出

常用环境变量：
  DATA_DIR          本地数据目录（默认 "/data"）；单实例锁优先放这里，未设置时放在 SQLite 数据库文件旁
  LOG_LEVEL         日志级别：debug、info、warn、error（默认 "info"）
  APP_ENV           运行环境（默认 "development"；镜像内为 "production"）

示例：
  beehive
  beehive --listen 127.0.0.1:8080
  beehive -v

退出码：
  0  正常退出、显示帮助或版本
  1  启动或运行失败
  2  命令行用法错误（未知选项或参数、选项缺值）
`

// writeUsage 把帮助写到 w；帮助本身不依赖日志器，便于在配置加载前使用。
func writeUsage(w io.Writer) {
	_, _ = io.WriteString(w, usageText)
}

// parseCLI 解析 GNU 风格选项：短选项单横线、长选项双横线，位置参数一律视为用法错误。
// 单横线形式的长选项（如 -listen）与其他未知参数一样被拒绝。
func parseCLI(args []string) (cliOptions, error) {
	opts := cliOptions{listen: ":8080"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help":
			opts.help = true
		case arg == "-v" || arg == "--version":
			opts.showVersion = true
		case arg == "--version-json":
			opts.showVersionJSON = true
		case arg == "--listen":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return cliOptions{}, errUsage
			}
			i++
			opts.listen = args[i]
		case strings.HasPrefix(arg, "--listen="):
			value := strings.TrimPrefix(arg, "--listen=")
			if value == "" {
				return cliOptions{}, errUsage
			}
			opts.listen = value
		default:
			return cliOptions{}, errUsage
		}
	}
	return opts, nil
}
