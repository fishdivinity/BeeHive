package main

import (
	"fmt"
	"io"
)

// writeInitialAdminCredentials 在自动生成首个管理员时把凭证输出到 stdout 一次。
//
// 直接写 stdout 而不经过日志器：结果不随 LOG_LEVEL 被过滤，也不进入管理端可查询的
// 内存日志环；明文只应出现在首次创建过程里，文件与后续启动都不再输出。
func writeInitialAdminCredentials(w io.Writer, email, password, passwordFile string) error {
	_, err := fmt.Fprintf(w,
		"首次启动初始管理员凭证（仅本次创建输出，请登录后立即修改密码）：\n  email: %s\n  password: %s\n  凭证文件: %s\n",
		email, password, passwordFile)
	return err
}
