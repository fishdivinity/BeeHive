// Command licensegen 生成 THIRD_PARTY_LICENSES.md。
//
// 本项目以 AGPL-3.0 发布，二进制里链接了二十多个 MIT / BSD 依赖。
// 这些许可要求在分发副本时保留版权声明与许可全文，发布 Docker 镜像也属于分发。
// 清单由本命令生成，并在 make verify 中检查是否过期，避免手工维护时遗漏。
//
// 本命令不联网，也不调用 go 命令，只读取 go.mod 与模块缓存（GOMODCACHE），
// 因此可以在 CI 与离线环境中运行。
package main

import (
	"flag"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
)

const header = `# 第三方依赖许可

> 本文件由 ` + "`make licenses`" + ` 生成（` + "`cmd/licensegen`" + `），**请勿手改**。
> 改动依赖后必须重新生成；` + "`make verify`" + ` 会校验它是否过期。
>
> 本项目以 AGPL-3.0 发布（见 [LICENSE](LICENSE)）；下列依赖按其各自许可分发，
> 二进制与容器镜像中随附本文件（镜像内路径 ` + "`/usr/share/doc/beehive/`" + `）。

`

// licenseGlobs 是模块根目录下需要收录的文件。
// PATENTS 一起收：BSD 依赖（如 golang.org/x/*）把附加专利授权放在这个文件里。
var licenseGlobs = []string{"LICEN[CS]E*", "COPYING*", "NOTICE*", "PATENTS*"}

// module 是一个依赖及其许可文件。
type module struct {
	Path    string
	Version string
	Files   []licenseFile
}

// licenseFile 是一个许可文件。
type licenseFile struct {
	Name string
	Body string
}

func main() {
	out := flag.String("out", "THIRD_PARTY_LICENSES.md", "输出文件")
	check := flag.Bool("check", false, "只校验生成物是否最新，不写文件")
	modFile := flag.String("mod", "go.mod", "go.mod 路径")
	flag.Parse()

	modules, err := collect(*modFile)
	if err != nil {
		fail(err)
	}
	rendered := render(modules)

	if *check {
		existing, err := os.ReadFile(*out)
		if err != nil {
			fail(fmt.Errorf("读 %s：%w（先跑 make licenses）", *out, err))
		}
		if string(existing) != rendered {
			fail(fmt.Errorf("%s 与 go.mod 不一致：重新运行 make licenses", *out))
		}
		fmt.Printf("%s 与依赖一致（%d 个模块）\n", *out, len(modules))
		return
	}

	if err := os.WriteFile(*out, []byte(rendered), 0o644); err != nil {
		fail(fmt.Errorf("写 %s：%w", *out, err))
	}
	fmt.Printf("已写出 %s：%d 个模块 / %d 个许可文件\n", *out, len(modules), countFiles(modules))
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "licensegen:", err)
	os.Exit(1)
}

// parseRequires 只读 require 块与单行 require，刻意不读 replace：
// 替换项说的是「用哪个版本替代」，不是独立依赖，收进许可清单会重复。
func parseRequires(goMod string) []module {
	var out []module
	inBlock := false
	for rawLine := range strings.SplitSeq(goMod, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			if m, ok := parseRequireLine(line); ok {
				out = append(out, m)
			}
			continue
		}
		if line == "require (" {
			inBlock = true
			continue
		}
		if rest, ok := strings.CutPrefix(line, "require "); ok {
			if m, ok := parseRequireLine(rest); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// parseRequireLine 解析 `路径 v版本 [// 注释]`。
func parseRequireLine(line string) (module, bool) {
	if i := strings.Index(line, "//"); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) != 2 || !strings.HasPrefix(fields[1], "v") {
		return module{}, false
	}
	return module{Path: fields[0], Version: fields[1]}, true
}

func countFiles(modules []module) int {
	total := 0
	for _, m := range modules {
		total += len(m.Files)
	}
	return total
}

// collect 按 go.mod 的 require 列表读模块缓存。
func collect(modFile string) ([]module, error) {
	raw, err := os.ReadFile(modFile)
	if err != nil {
		return nil, fmt.Errorf("读 %s：%w", modFile, err)
	}
	cache, err := moduleCache()
	if err != nil {
		return nil, err
	}

	matches := parseRequires(string(raw))
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s 里没有 require 项", modFile)
	}
	seen := map[string]bool{}
	modules := make([]module, 0, len(matches))
	for _, m := range matches {
		path, version := m.Path, m.Version
		if seen[path] {
			continue
		}
		seen[path] = true
		dir := filepath.Join(cache, escapePath(path)+"@"+escapePath(version))
		files, err := readLicenses(dir)
		if err != nil {
			return nil, fmt.Errorf("模块 %s：%w", path, err)
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("模块 %s 在 %s 里没有许可文件（先跑 go mod download）", path, dir)
		}
		modules = append(modules, module{Path: path, Version: version, Files: files})
	}
	sort.Slice(modules, func(i, j int) bool { return modules[i].Path < modules[j].Path })
	return modules, nil
}

// moduleCache 依次取进程环境、`go env -w` 写入的配置文件、GOPATH/pkg/mod、~/go/pkg/mod。
//
// 第三种情况不是多余的：`go env -w GOMODCACHE=…` 只写配置文件，不进进程环境，
// 直接读 os.Getenv 会拿到空值并退回 GOPATH，然后报「找不到模块目录」。
func moduleCache() (string, error) {
	if v := os.Getenv("GOMODCACHE"); v != "" {
		return v, nil
	}
	if v := goEnvFileValue("GOMODCACHE"); v != "" {
		return v, nil
	}
	gopath := build.Default.GOPATH
	if gopath != "" {
		first, _, _ := strings.Cut(gopath, string(os.PathListSeparator))
		if first != "" {
			return filepath.Join(first, "pkg", "mod"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("定位模块缓存：%w（设 GOMODCACHE 指过去）", err)
	}
	return filepath.Join(home, "go", "pkg", "mod"), nil
}

// goEnvFileValue 读 `go env -w` 的配置文件（Windows 是 %APPDATA%\go\env）。
func goEnvFileValue(key string) string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, "go", "env"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name != key {
			continue
		}
		return strings.TrimSpace(value)
	}
	return ""
}

// escapePath 还原模块缓存的目录名：大写字母前加 `!` 并转小写。
func escapePath(p string) string {
	var b strings.Builder
	for _, r := range p {
		if unicode.IsUpper(r) {
			b.WriteByte('!')
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// readLicenses 读模块根目录下的许可文件，按文件名排序；行尾统一成 LF。
func readLicenses(dir string) ([]licenseFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读目录 %s：%w", dir, err)
	}
	var files []licenseFile
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !matchesAny(entry.Name(), licenseGlobs) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("读 %s：%w", entry.Name(), err)
		}
		files = append(files, licenseFile{
			Name: entry.Name(),
			Body: normalize(string(body)),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

func matchesAny(name string, globs []string) bool {
	for _, glob := range globs {
		if ok, _ := filepath.Match(glob, name); ok {
			return true
		}
	}
	return false
}

// normalize 统一行尾、去掉行尾空白与文件末尾多余空行，让生成物跨平台稳定。
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// render 生成文档。输出必须只依赖输入（模块按路径排序、文件按名字排序），
// 否则 -check 会在不同机器上抖动。
func render(modules []module) string {
	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, "共 %d 个模块、%d 个许可文件。\n\n", len(modules), countFiles(modules))
	b.WriteString("| 模块 | 版本 | 许可（粗分类） |\n|---|---|---|\n")
	for _, m := range modules {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", m.Path, m.Version, family(m))
	}
	b.WriteString("\n## 许可正文\n")
	for _, m := range modules {
		fmt.Fprintf(&b, "\n### %s %s\n", m.Path, m.Version)
		for _, f := range m.Files {
			fmt.Fprintf(&b, "\n#### %s\n\n````text\n%s\n````\n", f.Name, f.Body)
		}
	}
	return b.String()
}

// family 给出粗分类，给人看；法律效力以正文为准。
//
// 只看**主许可文件**（LICENSE / COPYING）：`LICENSE-3RD-PARTY.md` 这类附件是随包代码的声明，
// 拿它分类会把「BSD 包内嵌了公共领域的 SQLite」误判成整包公共领域。
// 主文件里出现多种许可时（如 klauspost/compress 的 BSD + Apache + MIT）全部列出。
func family(m module) string {
	labels := detect(primaryFile(m).Body)
	if len(labels) == 0 {
		return "见正文"
	}
	return strings.Join(labels, " + ")
}

// primaryFile 取主许可文件；没有标准命名时退回第一个。
func primaryFile(m module) licenseFile {
	for _, want := range []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "COPYING", "COPYING.md"} {
		for _, f := range m.Files {
			if strings.EqualFold(f.Name, want) {
				return f
			}
		}
	}
	return m.Files[0]
}

// detect 按固定顺序识别许可类型；顺序固定是为了让生成物稳定。
func detect(text string) []string {
	var out []string
	add := func(label string) {
		if slices.Contains(out, label) {
			return
		}
		out = append(out, label)
	}
	switch {
	case strings.Contains(text, "GNU AFFERO"):
		add("AGPL-3.0")
	case strings.Contains(text, "GNU LESSER"):
		add("LGPL")
	case strings.Contains(text, "GNU GENERAL PUBLIC"):
		add("GPL")
	}
	if strings.Contains(text, "Mozilla Public License") {
		add("MPL-2.0")
	}
	if strings.Contains(text, "Apache License") {
		add("Apache-2.0")
	}
	if strings.Contains(text, "Redistribution and use in source and binary forms") {
		if strings.Contains(text, "Neither the name") {
			add("BSD-3-Clause")
		} else {
			add("BSD-2-Clause")
		}
	}
	if strings.Contains(text, "Permission is hereby granted, free of charge") {
		add("MIT")
	}
	if strings.Contains(text, "ISC License") {
		add("ISC")
	}
	if strings.Contains(strings.ToLower(text), "public domain") {
		add("Public Domain")
	}
	return out
}
