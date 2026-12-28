package config

import (
	"strings"
	"testing"
)

// TestDatabasePath 固定 DATABASE_URL 的解析规则。
//
// 三斜杠与四斜杠只差一个字符，但一个是相对路径、一个是绝对路径；
// 解析错不会立刻报错，只会在另一个目录里建出一个空库，到同步时才发现对不上。
func TestDatabasePath(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"契约默认值", "sqlite:///./beecount.db", "./beecount.db"},
		{"容器内绝对路径", "sqlite:////data/beecount.db", "/data/beecount.db"},
		{"Windows 盘符", "sqlite:///C:/beehive/beecount.db", "C:/beehive/beecount.db"},
		{"查询串不算文件名", "sqlite:///./x.db?cache=shared", "./x.db"},
		{"前后空白", "  sqlite:///./a.db  ", "./a.db"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{DatabaseURL: c.url}
			got, err := cfg.DatabasePath()
			if err != nil {
				t.Fatalf("解析 %q 失败：%v", c.url, err)
			}
			if got != c.want {
				t.Fatalf("解析 %q = %q，期望 %q", c.url, got, c.want)
			}
		})
	}
}

// TestDatabasePathRejects 锁住拒绝路径：宁可不启动，也不要静默回落到一个本地空库。
func TestDatabasePathRejects(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"空值", "", "为空"},
		{"postgres", "postgresql+psycopg://u:p@db:5432/beecount", "只支持 sqlite"},
		{"mysql", "mysql+pymysql://u:p@db/beecount", "只支持 sqlite"},
		{"双斜杠带主机", "sqlite://localhost/x.db", "sqlite:///文件路径"},
		{"没有路径", "sqlite:///", "路径为空"},
		{"只有查询串", "sqlite:///?cache=shared", "路径为空"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{DatabaseURL: c.url}
			_, err := cfg.DatabasePath()
			if err == nil {
				t.Fatalf("%q 应当被拒绝", c.url)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误 %q 不含 %q", err.Error(), c.want)
			}
		})
	}
}
