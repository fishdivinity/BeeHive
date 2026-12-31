package etl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const postgreSQLSourceRejection = "检测到 PostgreSQL 源（%s）。当前版本只支持从 SQLite 源迁移；BeeCount-Cloud 不提供 PostgreSQL → SQLite 转换。请勿直接把 DATABASE_URL 改为 SQLite（不会搬运数据）；请保留源 PostgreSQL 数据，等待后续版本支持 PG 源迁移。\n\n单用户自用实例可考虑改用 BeeCount App 的移动端同步：先确认手机端已完整保存账本与附件/小票，再把 App 连接到新的 BeeHive 服务并完成同步；确认新服务数据完整前请保留旧数据。多用户、共享账本或仅存于旧服务器的数据不适用。"

// rejectPostgreSQLSource 在打开源库前识别 PostgreSQL 连接串、数据目录或备份，
// 避免把明显不属于 SQLite 迁移路径的输入当作损坏的 SQLite 文件处理。
func rejectPostgreSQLSource(from string) error {
	kind, ok := detectPostgreSQLSource(from)
	if !ok {
		return nil
	}
	return fmt.Errorf(postgreSQLSourceRejection, kind)
}

// detectPostgreSQLSource 只做只读嗅探，不记录输入内容，避免连接串中的凭据进入
// 报错或迁移报告。识别范围覆盖 PostgreSQL 连接串、PG_VERSION 数据目录、
// pg_dump SQL 文件、自定义格式备份和目录格式备份。
func detectPostgreSQLSource(from string) (string, bool) {
	from = strings.TrimSpace(from)
	if from == "" {
		return "", false
	}
	lower := strings.ToLower(from)
	if strings.HasPrefix(lower, "postgres://") ||
		strings.HasPrefix(lower, "postgresql://") ||
		strings.HasPrefix(lower, "postgresql+") {
		return "连接串", true
	}
	info, err := os.Stat(from)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		if isRegularFile(filepath.Join(from, "PG_VERSION")) {
			return "数据目录", true
		}
		if fileHasPGDMPHeader(filepath.Join(from, "toc.dat")) {
			return "备份目录", true
		}
		return "", false
	}
	if !info.Mode().IsRegular() {
		return "", false
	}
	f, err := os.Open(from)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, readErr := io.ReadFull(f, head)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return "", false
	}
	head = head[:n]
	if hasPGDMPHeader(head) || bytes.Contains(head, []byte("PostgreSQL database dump")) {
		return "备份文件", true
	}
	return "", false
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func fileHasPGDMPHeader(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 5)
	n, readErr := io.ReadFull(f, head)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return false
	}
	return hasPGDMPHeader(head[:n])
}

func hasPGDMPHeader(data []byte) bool {
	return len(data) >= 5 && string(data[:5]) == "PGDMP"
}
