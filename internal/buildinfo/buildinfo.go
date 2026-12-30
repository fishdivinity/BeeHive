// Package buildinfo 报告当前运行二进制的构建与工具链元数据。
package buildinfo

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
)

// Info 是本进程的构建元数据，供 CLI 诊断与日志使用。
// Version、Commit 与 BuildTime 来自 -ldflags；GoVersion 与平台相关
// 字段描述实际产出该二进制的工具链。
type Info struct {
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	BuildTime   string `json:"build_time"`
	GoVersion   string `json:"go_version"`
	GOOS        string `json:"goos"`
	GOARCH      string `json:"goarch"`
	VCSRevision string `json:"vcs_revision,omitempty"`
	VCSTime     string `json:"vcs_time,omitempty"`
	VCSModified *bool  `json:"vcs_modified,omitempty"`
}

// Collect 把注入的构建变量与运行时、内嵌的 VCS 数据合并起来。
func Collect(version, commit, buildTime string) Info {
	info := Info{
		Version:   version,
		Commit:    commit,
		BuildTime: buildTime,
		GoVersion: runtime.Version(),
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		applyBuildInfo(&info, bi)
	}
	return info
}

func applyBuildInfo(info *Info, bi *debug.BuildInfo) {
	if bi == nil {
		return
	}
	for _, setting := range bi.Settings {
		switch setting.Key {
		case "vcs.revision":
			info.VCSRevision = strings.TrimSpace(setting.Value)
		case "vcs.time":
			info.VCSTime = strings.TrimSpace(setting.Value)
		case "vcs.modified":
			switch strings.TrimSpace(setting.Value) {
			case "true":
				value := true
				info.VCSModified = &value
			case "false":
				value := false
				info.VCSModified = &value
			}
		}
	}
}

// WriteText 输出人类可读的 key/value 诊断报告。
func WriteText(w io.Writer, info Info) error {
	if _, err := fmt.Fprintf(w, "version: %s\ncommit: %s\nbuild_time: %s\ngo_version: %s\ngoos: %s\ngoarch: %s\n",
		info.Version, info.Commit, info.BuildTime, info.GoVersion, info.GOOS, info.GOARCH); err != nil {
		return err
	}
	if info.VCSRevision != "" {
		if _, err := fmt.Fprintf(w, "vcs_revision: %s\n", info.VCSRevision); err != nil {
			return err
		}
	}
	if info.VCSTime != "" {
		if _, err := fmt.Fprintf(w, "vcs_time: %s\n", info.VCSTime); err != nil {
			return err
		}
	}
	if info.VCSModified != nil {
		if _, err := fmt.Fprintf(w, "vcs_modified: %t\n", *info.VCSModified); err != nil {
			return err
		}
	}
	return nil
}

// WriteJSON 输出一个紧凑的 JSON 对象并追加换行。
func WriteJSON(w io.Writer, info Info) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(info)
}
