// Package buildinfo reports the running binary's build and toolchain metadata.
package buildinfo

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
)

// Info is the local process build metadata used by CLI diagnostics and logs.
// Version, Commit and BuildTime come from -ldflags; GoVersion and the platform
// fields describe the toolchain that actually produced the binary.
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

// Collect combines injected build variables with runtime and embedded VCS data.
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

// WriteText writes a human-readable key/value diagnostic report.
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

// WriteJSON writes one compact JSON object followed by a newline.
func WriteJSON(w io.Writer, info Info) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(info)
}
