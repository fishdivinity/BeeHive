package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// logBody 拼一份更新日志：标题 + 若干版本小节（从新到旧）。
func logBody(title, unreleased string, sections ...string) string {
	var b strings.Builder
	b.WriteString(title)
	b.WriteString("\n\n")
	if unreleased != "" {
		b.WriteString("## " + unreleased + "\n\n### 新增\n\n- 未发布条目\n\n")
	}
	for _, s := range sections {
		b.WriteString(s)
	}
	return b.String()
}

func versionBlock(version, body string) string {
	date := "2026-12-01"
	return "## " + version + " - " + date + "\n\n### 新增\n\n- " + body + "\n\n"
}

// 第一屏写「格式参考……」这类元说明时，check 必须拦住——这正是参考仓库踩过的坑。
func TestCheckRejectsPreamble(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, zhLogPath),
		"# 更新日志\n\n格式参考 Keep a Changelog。\n\n"+versionBlock("1.0.0", "甲"))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "Unreleased", versionBlock("1.0.0", "a")))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "开头") {
		t.Fatalf("开头有说明时应失败，得到 %v", err)
	}
}

func TestCheckAcceptsCleanLogs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, zhLogPath), logBody("# 更新日志", "未发布", versionBlock("1.0.0", "甲")))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "Unreleased", versionBlock("1.0.0", "a")))

	if err := runCheck([]string{"-dir", dir}); err != nil {
		t.Fatalf("干净的更新日志不该失败：%v", err)
	}
}

func TestCheckRejectsVersionMismatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, zhLogPath),
		logBody("# 更新日志", "", versionBlock("1.1.0", "甲"), versionBlock("1.0.0", "乙")))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "", versionBlock("1.0.0", "a")))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "对不上") {
		t.Fatalf("中英版本数不同应失败，得到 %v", err)
	}
}

func TestCheckRejectsVersionOrder(t *testing.T) {
	dir := t.TempDir()
	body := "# 更新日志\n\n" + versionBlock("1.0.0", "甲") + versionBlock("1.1.0", "乙")
	writeFile(t, filepath.Join(dir, zhLogPath), body)
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "", versionBlock("1.1.0", "b"), versionBlock("1.0.0", "a")))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "从新到旧") {
		t.Fatalf("版本顺序反了应失败，得到 %v", err)
	}
}

func TestCheckRejectsVPrefixedVersion(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, zhLogPath), logBody("# 更新日志", "", versionBlock("v1.0.0", "甲")))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "", versionBlock("v1.0.0", "a")))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "版本标题格式不对") {
		t.Fatalf("带 v 前缀的版本标题应被拒绝，得到 %v", err)
	}
}

func TestArchiveMovesOldestAndKeepsChain(t *testing.T) {
	dir := t.TempDir()
	versions := []string{
		"1.9.0", "1.8.0", "1.7.0", "1.6.0", "1.5.0",
		"1.4.0", "1.3.0", "1.2.0", "1.1.0", "1.0.0",
	}
	var zh, en strings.Builder
	for _, v := range versions {
		zh.WriteString(versionBlock(v, "条目 "+v))
		en.WriteString(versionBlock(v, "entry "+v))
	}
	writeFile(t, filepath.Join(dir, zhLogPath), logBody("# 更新日志", "未发布", zh.String()))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "Unreleased", en.String()))

	if err := runArchive([]string{"-dir", dir}); err != nil {
		t.Fatalf("归档失败：%v", err)
	}

	root := readFile(t, filepath.Join(dir, zhLogPath))
	if strings.Contains(root, "1.4.0") || strings.Contains(root, "1.0.0") {
		t.Fatal("最老的五个版本应当已从根文件移走")
	}
	if !strings.Contains(root, "CHANGELOG-archive.md") {
		t.Fatal("根文件末尾应当有归档链接")
	}
	if !strings.Contains(root, "1.5.0") {
		t.Fatal("保留的版本不该被误删")
	}

	archive := readFile(t, filepath.Join(dir, zhArchivePath))
	if strings.Index(archive, "1.1.0") > strings.Index(archive, "1.0.0") {
		t.Fatal("归档文件里也必须从新到旧")
	}
	if readFile(t, filepath.Join(dir, enArchivePath)) == "" {
		t.Fatal("英文归档没写出来")
	}

	if err := runCheck([]string{"-dir", dir}); err != nil {
		t.Fatalf("归档后 check 应当通过：%v", err)
	}

	// 再跑一次没有可搬的，不改文件。
	if err := runArchive([]string{"-dir", dir}); err != nil {
		t.Fatalf("重复归档失败：%v", err)
	}
	if readFile(t, filepath.Join(dir, zhLogPath)) != root {
		t.Fatal("没有可归档的版本时不该改根文件")
	}
}

func TestCheckRejectsArchiveOverdue(t *testing.T) {
	dir := t.TempDir()
	versions := []string{"1.5.0", "1.4.0", "1.3.0", "1.2.0", "1.1.0", "1.0.0"}
	var zh, en strings.Builder
	for _, v := range versions {
		zh.WriteString(versionBlock(v, "条目 "+v))
		en.WriteString(versionBlock(v, "entry "+v))
	}
	writeFile(t, filepath.Join(dir, zhLogPath), logBody("# 更新日志", "", zh.String()))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "", en.String()))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "超过保留量 5") || !strings.Contains(err.Error(), "changelog-archive") {
		t.Fatalf("超过保留量时应提示归档，得到 %v", err)
	}
}

func TestCheckRejectsBrokenArchiveChain(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, zhLogPath), logBody("# 更新日志", "", versionBlock("1.0.0", "甲")))
	writeFile(t, filepath.Join(dir, enLogPath), logBody("# Changelog", "", versionBlock("1.0.0", "a")))
	// 归档文件存在、根文件却没有链接。
	writeFile(t, filepath.Join(dir, zhArchivePath), "# 更新日志归档\n\n"+versionBlock("0.9.0", "旧"))
	writeFile(t, filepath.Join(dir, enArchivePath), "# Changelog archive\n\n"+versionBlock("0.9.0", "old"))

	err := runCheck([]string{"-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "归档链接") {
		t.Fatalf("缺归档链接应失败，得到 %v", err)
	}
}

func TestNotesExpandsRelativeLinks(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "CHANGELOG.md"), logBody("# 更新日志", "", versionBlock("1.0.0", "甲")))
	writeFile(t, filepath.Join(dir, "1.0.0.md"),
		"# 1.0.0\n\n见 [CHANGELOG](../CHANGELOG.md)。\n")
	out := filepath.Join(dir, "out.md")

	err := runNotes([]string{
		"-version", "1.0.0",
		"-repo", "fishdivinity/BeeHive",
		"-log", filepath.Join(dir, "CHANGELOG.md"),
		"-dir", dir,
		"-out", out,
	})
	if err != nil {
		t.Fatalf("生成正文失败：%v", err)
	}
	body := readFile(t, out)
	want := "https://github.com/fishdivinity/BeeHive/blob/1.0.0/CHANGELOG.md"
	if !strings.Contains(body, want) {
		t.Fatalf("相对链接没展开成 %s：\n%s", want, body)
	}
	if strings.Contains(body, "](../") {
		t.Fatal("不该残留相对链接")
	}
}

func TestExpandReleaseLinks(t *testing.T) {
	source := strings.Join([]string{
		"见 [更新日志](../CHANGELOG.md#升级须知)、![架构图](../docs/架构图.png) 和 [本页](#这版做了什么)。",
		"保留 [外部链接](https://example.com/a) 与 [协议相对链接](//example.com/b)。",
	}, "\n")
	got, err := expandReleaseLinks(source, "fishdivinity/BeeHive", "1.0.0", "releases/1.0.0.md")
	if err != nil {
		t.Fatalf("展开链接失败：%v", err)
	}
	for _, want := range []string{
		"[更新日志](https://github.com/fishdivinity/BeeHive/blob/1.0.0/CHANGELOG.md#升级须知)",
		"![架构图](https://github.com/fishdivinity/BeeHive/blob/1.0.0/docs/架构图.png)",
		"[本页](#这版做了什么)",
		"[外部链接](https://example.com/a)",
		"[协议相对链接](//example.com/b)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %s：\n%s", want, got)
		}
	}
}

func TestExpandReleaseLinksRejectsEscape(t *testing.T) {
	_, err := expandReleaseLinks("[越界](../../secret.md)", "fishdivinity/BeeHive", "1.0.0", "releases/1.0.0.md")
	if err == nil || !strings.Contains(err.Error(), "越出仓库") {
		t.Fatalf("越出仓库的链接应失败，得到 %v", err)
	}
}

func TestExpandReleaseLinksRejectsMain(t *testing.T) {
	for _, kind := range []string{"blob", "tree"} {
		source := "[旧地址](https://github.com/fishdivinity/BeeHive/" + kind + "/main/CHANGELOG.md)"
		_, err := expandReleaseLinks(source, "fishdivinity/BeeHive", "1.0.0", "releases/1.0.0.md")
		if err == nil || !strings.Contains(err.Error(), "不能指向 main") {
			t.Fatalf("%s/main 应被拒绝，得到 %v", kind, err)
		}
	}
}

func TestNotesMissingFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "CHANGELOG.md"), logBody("# 更新日志", "", versionBlock("1.0.0", "甲")))
	err := runNotes([]string{
		"-version", "1.0.0", "-repo", "a/b",
		"-log", filepath.Join(dir, "CHANGELOG.md"),
		"-dir", dir,
	})
	if err == nil || !strings.Contains(err.Error(), "TEMPLATE.md") {
		t.Fatalf("缺发布说明时应提示模板，得到 %v", err)
	}
}

func TestNotesRejectsVersionMissingFromChangelog(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "CHANGELOG.md"), logBody("# 更新日志", "", versionBlock("1.0.0", "甲")))
	writeFile(t, filepath.Join(dir, "1.1.0.md"), "# 1.1.0\n")

	err := runNotes([]string{
		"-version", "1.1.0", "-repo", "a/b",
		"-log", filepath.Join(dir, "CHANGELOG.md"),
		"-dir", dir,
	})
	if err == nil || !strings.Contains(err.Error(), "先补更新日志") {
		t.Fatalf("更新日志缺这一版时应失败，得到 %v", err)
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"1.10.0", "1.9.0", 1},
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.0-alpha.1", 1},
		{"1.0.0-alpha.2", "1.0.0-alpha.1", 1},
	}
	for _, c := range cases {
		if got := compareVersion(c.a, c.b); got != c.want {
			t.Fatalf("compareVersion(%s, %s) = %d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
