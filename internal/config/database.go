package config

import (
	"fmt"
	"strings"
)

// DatabasePath 把 DATABASE_URL 解析成 SQLite 数据库文件路径。
//
// 只认 SQLAlchemy 的两种写法：`sqlite:///相对路径` 与 `sqlite:////绝对路径`
// （第三个斜杠之后就是路径；四个斜杠时第四个斜杠是绝对路径的首字符）。
// 其余写法一律报错：写成 `sqlite://` 双斜杠时主机部分会被当成路径的一部分，
// 静默接受会让数据落到意想不到的位置。
//
// 其它方言（postgresql / mysql）留到 v1.1.0，启动期直接拒绝。
// 不能回落成 SQLite：部署方会以为连上了自己的库，实际数据落在本地文件里。
func (c *Config) DatabasePath() (string, error) {
	raw := strings.TrimSpace(c.DatabaseURL)
	if raw == "" {
		return "", fmt.Errorf("DATABASE_URL 为空")
	}
	const scheme = "sqlite:"
	if !strings.HasPrefix(raw, scheme) {
		return "", fmt.Errorf("DATABASE_URL=%q：v1 只支持 sqlite", raw)
	}
	rest := raw[len(scheme):]
	if !strings.HasPrefix(rest, "///") {
		return "", fmt.Errorf("DATABASE_URL=%q：需要 sqlite:///文件路径 或 sqlite:////绝对路径", raw)
	}
	path := strings.TrimPrefix(rest, "///")
	// 查询串属于驱动参数（如 ?cache=shared），不是文件名的一部分。
	if cut := strings.IndexAny(path, "?#"); cut >= 0 {
		path = path[:cut]
	}
	if path == "" {
		return "", fmt.Errorf("DATABASE_URL=%q：路径为空", raw)
	}
	return path, nil
}
