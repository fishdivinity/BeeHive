// Package backup 承载备份管理域：rclone 配置/执行、DB 快照、打包加密、
// 保留期清理、restore 隔离下载解包与 cron 调度。
//
// 语义对齐上游 src/services/backup/*（fbcd7d5）。
package backup

import (
	"regexp"
	"sort"
	"time"
)

// 备份文件名三种都接：加密 remote 的 `<label>.zip`、明文 `<label>.tar.gz`、
// 老格式 `<label>Z.tar.gz` / `.tar.gz.age`。
var backupNameRe = regexp.MustCompile(`^(\d{8})-(\d{6})(Z?)(?:\.zip|\.tar\.gz(?:\.age)?)$`)

// RemoteFile 是 rclone lsjson 单条结果里 retention 关心的子集。
type RemoteFile struct {
	Name      string
	Timestamp time.Time // 解析出的 UTC 时间
}

// ParseBackupFilename 解析备份文件名时间戳。
// 带 Z 后缀按 UTC；无后缀按 localTz（默认系统本地时区）解释后转 UTC。
func ParseBackupFilename(name string, localTz *time.Location) (time.Time, bool) {
	m := backupNameRe.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	naive, err := time.ParseInLocation("20060102150405", m[1]+m[2], time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	if m[3] == "Z" {
		return naive.UTC(), true
	}
	if localTz == nil {
		localTz = time.Local
	}
	return time.Date(naive.Year(), naive.Month(), naive.Day(), naive.Hour(), naive.Minute(), naive.Second(), 0, localTz).UTC(), true
}

// FilterBackupFiles 从 rclone lsjson 输出里挑出备份文件（忽略目录与不匹配名）。
// 每项读取 Name，缺省回退 Path；IsDir 为 true 跳过。
func FilterBackupFiles(items []map[string]any, localTz *time.Location) []RemoteFile {
	out := make([]RemoteFile, 0)
	for _, it := range items {
		name, _ := it["Name"].(string)
		if name == "" {
			name, _ = it["Path"].(string)
		}
		if isDir, _ := it["IsDir"].(bool); isDir {
			continue
		}
		ts, ok := ParseBackupFilename(name, localTz)
		if !ok {
			continue
		}
		out = append(out, RemoteFile{Name: name, Timestamp: ts})
	}
	return out
}

// ComputeRetentionDeletes 返回应删除的文件列表。
// 规则：timestamp < now - retention_days → 待删；但全局至少保留 keepAtLeast 份。
// retentionDays < 1 时夹到 1。
func ComputeRetentionDeletes(files []RemoteFile, retentionDays int, now time.Time, keepAtLeast int, localTz *time.Location) []RemoteFile {
	if retentionDays < 1 {
		retentionDays = 1
	}
	_ = localTz
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	byTime := append([]RemoteFile(nil), files...)
	sort.SliceStable(byTime, func(i, j int) bool {
		return byTime[i].Timestamp.After(byTime[j].Timestamp)
	})
	toDelete := make([]RemoteFile, 0)
	for _, f := range byTime {
		if f.Timestamp.Before(cutoff) {
			toDelete = append(toDelete, f)
		}
	}
	keepCount := len(byTime) - len(toDelete)
	if keepCount < keepAtLeast {
		rescue := min(keepAtLeast-keepCount, len(toDelete))
		toDelete = toDelete[rescue:]
	}
	return toDelete
}
