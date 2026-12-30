package buildinfo

import (
	"bytes"
	"encoding/json"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestDefaultVersionIsNumericSemver(t *testing.T) {
	got := DefaultVersion()
	if !regexp.MustCompile(`^\d+\.\d+\.\d+(?:-alpha\.\d+)?$`).MatchString(got) {
		t.Fatalf("DefaultVersion = %q，应为不带 v 前缀的语义化版本号", got)
	}
}

func TestCollectIncludesRuntimeAndInjectedValues(t *testing.T) {
	info := Collect("1.2.3", "abc1234", "2026-12-24T08:00:00Z")
	if info.Version != "1.2.3" || info.Commit != "abc1234" || info.BuildTime != "2026-12-24T08:00:00Z" {
		t.Fatalf("injected values lost: %+v", info)
	}
	if info.GoVersion != runtime.Version() {
		t.Fatalf("GoVersion = %q, want %q", info.GoVersion, runtime.Version())
	}
	if info.GOOS != runtime.GOOS || info.GOARCH != runtime.GOARCH {
		t.Fatalf("platform = %s/%s, want %s/%s", info.GOOS, info.GOARCH, runtime.GOOS, runtime.GOARCH)
	}
}

func TestApplyBuildInfoReadsVCSSettings(t *testing.T) {
	info := Info{}
	applyBuildInfo(&info, &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: "deadbeef"},
		{Key: "vcs.time", Value: "2026-12-24T08:00:00Z"},
		{Key: "vcs.modified", Value: "true"},
		{Key: "GOOS", Value: "ignored"},
	}})
	if info.VCSRevision != "deadbeef" || info.VCSTime != "2026-12-24T08:00:00Z" {
		t.Fatalf("vcs metadata = %+v", info)
	}
	if info.VCSModified == nil || !*info.VCSModified {
		t.Fatalf("vcs.modified = %v, want true", info.VCSModified)
	}
	applyBuildInfo(&info, nil)
	if info.VCSRevision != "deadbeef" {
		t.Fatalf("nil build info changed value: %+v", info)
	}
}

func TestWriteTextAndJSONRenderDiagnostics(t *testing.T) {
	modified := true
	info := Info{
		Version:     "1.2.3",
		Commit:      "abc1234",
		BuildTime:   "2026-12-24T08:00:00Z",
		GoVersion:   "go1.27.5",
		GOOS:        "linux",
		GOARCH:      "amd64",
		VCSRevision: "deadbeef",
		VCSTime:     "2026-12-24T07:00:00Z",
		VCSModified: &modified,
	}
	var text bytes.Buffer
	if err := WriteText(&text, info); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	for _, want := range []string{"version: 1.2.3\n", "go_version: go1.27.5\n", "goos: linux\n", "vcs_revision: deadbeef\n", "vcs_modified: true\n"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("text output missing %q:\n%s", want, text.String())
		}
	}
	var encoded bytes.Buffer
	if err := WriteJSON(&encoded, info); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid JSON %q: %v", encoded.String(), err)
	}
	if decoded["go_version"] != "go1.27.5" || decoded["version"] != "1.2.3" || decoded["vcs_modified"] != true {
		t.Fatalf("JSON fields = %v", decoded)
	}
}

func TestWriteTextOmitsUnknownVCSFields(t *testing.T) {
	var text bytes.Buffer
	if err := WriteText(&text, Info{Version: "dev", GoVersion: "go1.27.5"}); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if strings.Contains(text.String(), "vcs_") {
		t.Fatalf("unexpected VCS fields:\n%s", text.String())
	}
}
