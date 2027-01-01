// Command changelog 维护更新日志与发布说明。
//
// 两个文件用途不同：CHANGELOG 逐条记录每次变更，会一直增长；
// releases/X.Y.Z.md 是单版摘要，只说明改了什么、是否需要升级。
// 下面的子命令和自动检查保证两者一致：
//
//	check    标题格式、版本顺序、中英两份一致、归档链完整（make verify 里跑）
//	archive  版本数超过保留量时，把最老的一组搬进归档文件
//	notes    由 releases/X.Y.Z.md 生成 Release 正文，并把相对链接展开成指向该版本的绝对地址
package main

import (
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	usageHint = "用法：changelog <check|archive|notes> [选项]"

	zhLogPath      = "CHANGELOG.md"
	enLogPath      = "CHANGELOG.en.md"
	zhArchivePath  = "CHANGELOG-archive.md"
	enArchivePath  = "CHANGELOG-archive.en.md"
	releasesDir    = "releases"
	defaultKeep    = 5
	langZH         = "zh"
	langEN         = "en"
	unreleasedZH   = "未发布"
	unreleasedEN   = "Unreleased"
	archiveRefBase = "https://github.com/"
)

// 版本小节：`## 1.0.1 - 2026-12-03`。未发布单独一个正则。
var (
	releasedRE   = regexp.MustCompile(`^## (\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?) - (\d{4}-\d{2}-\d{2})$`)
	unreleasedRE = regexp.MustCompile(`^## (` + unreleasedZH + `|` + unreleasedEN + `)$`)
	notesLinkRE  = regexp.MustCompile(`(!?\[[^\]]*\]\()([^)\s]+)(\))`)
	absoluteRE   = regexp.MustCompile(`(?i)^(?:[a-z][a-z0-9+.-]*:|//|#)`)
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usageHint)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "check":
		err = runCheck(os.Args[2:])
	case "archive":
		err = runArchive(os.Args[2:])
	case "notes":
		err = runNotes(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, usageHint)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n%s\n", os.Args[1], usageHint)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "changelog:", err)
		os.Exit(1)
	}
}

// doc 是一份更新日志的切分结果。切出来的是原文片段而不是重新排版出来的文本：
// 归档要原样搬运，任何重新排版都会在 diff 里留下噪音。
type doc struct {
	path   string
	lang   string
	prefix string // 标题行与第一个版本小节之间，只能是空行
	head   []section
	link   string // 指向归档文件的那一行（含行尾）
}

// section 是一个版本小节，text 含标题行。
type section struct {
	heading string // 去掉行尾的标题行
	name    string // "1.0.1"；未发布为空
	date    string
	text    string
}

func parseDoc(path, lang string) (*doc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读 %s：%w", path, err)
	}
	lines := splitLines(string(raw))
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "# ") {
		return nil, fmt.Errorf("%s：第一行必须是 \"# <标题>\"", path)
	}

	d := &doc{path: path, lang: lang}
	var prefix strings.Builder
	prefix.WriteString(lines[0])
	i := 1
	for ; i < len(lines) && !strings.HasPrefix(lines[i], "## "); i++ {
		prefix.WriteString(lines[i])
	}
	d.prefix = prefix.String()

	for i < len(lines) {
		head := strings.TrimRight(lines[i], "\r\n")
		var b strings.Builder
		b.WriteString(lines[i])
		i++
		for i < len(lines) && !strings.HasPrefix(lines[i], "## ") {
			b.WriteString(lines[i])
			i++
		}
		s := section{heading: head, text: b.String()}
		s.name, s.date = parseHeading(head)
		d.head = append(d.head, s)
	}

	if len(d.head) > 0 {
		last := &d.head[len(d.head)-1]
		if idx := strings.LastIndex(last.text, "\n> "); idx >= 0 &&
			strings.Contains(last.text[idx:], "CHANGELOG-archive") {
			d.link = last.text[idx+1:]
			last.text = last.text[:idx+1]
		}
	}
	return d, nil
}

func (d *doc) render() string {
	var b strings.Builder
	b.WriteString(d.prefix)
	for _, s := range d.head {
		b.WriteString(s.text)
	}
	b.WriteString(d.link)
	return b.String()
}

func parseHeading(head string) (name, date string) {
	if unreleasedRE.MatchString(head) {
		return "", ""
	}
	if m := releasedRE.FindStringSubmatch(head); m != nil {
		return m[1], m[2]
	}
	return "", ""
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.SplitAfter(s, "\n")
}

// versions 返回已发布版本，未发布不算。
func versions(d *doc) []string {
	out := make([]string, 0, len(d.head))
	for _, s := range d.head {
		if s.name != "" {
			out = append(out, s.name)
		}
	}
	return out
}

func validate(d *doc) error {
	if meta := strings.TrimSpace(stripTitle(d.prefix)); meta != "" {
		return fmt.Errorf("%s：标题之后、第一个版本小节之前不该有内容（开头直接是版本；格式要求见发布流程）", d.path)
	}
	seenUnreleased := false
	prev := ""
	for i, s := range d.head {
		if unreleasedRE.MatchString(s.heading) {
			if seenUnreleased {
				return fmt.Errorf("%s：出现了多个「未发布」小节", d.path)
			}
			if i != 0 {
				return fmt.Errorf("%s：「未发布」必须是第一个小节", d.path)
			}
			seenUnreleased = true
			continue
		}
		if s.name == "" {
			return fmt.Errorf("%s：版本标题格式不对：%q（要 \"## X.Y.Z - YYYY-MM-DD\"）", d.path, s.heading)
		}
		if _, err := time.Parse("2006-01-02", s.date); err != nil {
			return fmt.Errorf("%s：%s 的日期不是 YYYY-MM-DD：%q", d.path, s.name, s.date)
		}
		if prev != "" && compareVersion(s.name, prev) >= 0 {
			return fmt.Errorf("%s：版本必须从新到旧，%s 排在 %s 后面", d.path, s.name, prev)
		}
		prev = s.name
	}
	return nil
}

func stripTitle(prefix string) string {
	if _, after, ok := strings.Cut(prefix, "\n"); ok {
		return after
	}
	return ""
}

func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	dir := fs.String("dir", ".", "仓库根")
	if err := fs.Parse(args); err != nil {
		return err
	}

	roots := map[string]*doc{}
	for _, f := range langFiles() {
		d, err := parseDoc(filepath.Join(*dir, f.log), f.lang)
		if err != nil {
			return err
		}
		if err := validate(d); err != nil {
			return err
		}
		roots[f.lang] = d
	}
	if err := sameVersions(roots[langZH], roots[langEN]); err != nil {
		return err
	}

	for _, f := range langFiles() {
		path := filepath.Join(*dir, f.archive)
		archive, err := loadArchive(path, f.lang)
		if err != nil {
			return err
		}
		if err := checkArchive(roots[f.lang], archive, f.archive); err != nil {
			return err
		}
	}

	n := len(versions(roots[langZH]))
	if n > defaultKeep {
		return fmt.Errorf("根文件已有 %d 个版本，超过保留量 %d：运行 make changelog-archive 归档最旧的版本", n, defaultKeep)
	}
	fmt.Printf("更新日志一致：%d 个版本，中文与英文对得上\n", n)
	return nil
}

func loadArchive(path, lang string) (*doc, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	d, err := parseDoc(path, lang)
	if err != nil {
		return nil, err
	}
	if err := validate(d); err != nil {
		return nil, err
	}
	for _, s := range d.head {
		if s.name == "" {
			return nil, fmt.Errorf("%s：归档文件里不该有「未发布」小节", path)
		}
	}
	return d, nil
}

func sameVersions(zh, en *doc) error {
	zv, ev := versions(zh), versions(en)
	for i := 0; i < len(zv) && i < len(ev); i++ {
		if zv[i] != ev[i] {
			return fmt.Errorf("%s 与 %s 版本对不上：第 %d 个是 %s / %s", zh.path, en.path, i+1, zv[i], ev[i])
		}
	}
	if len(zv) != len(ev) {
		return fmt.Errorf("%s 有 %d 个版本，%s 有 %d 个", zh.path, len(zv), en.path, len(ev))
	}
	return nil
}

func checkArchive(root, archive *doc, archiveName string) error {
	if archive == nil || len(versions(archive)) == 0 {
		if root.link != "" {
			return fmt.Errorf("%s：末尾指向归档的链接没有对应内容（%s）", root.path, archiveName)
		}
		return nil
	}
	want := canonicalLink(root.lang)
	if root.link != want {
		return fmt.Errorf("%s：末尾缺少归档链接，应为\n%s", root.path, want)
	}
	rv, av := versions(root), versions(archive)
	for _, v := range rv {
		if slices.Contains(av, v) {
			return fmt.Errorf("%s 与 %s 都记录了 %s", root.path, archiveName, v)
		}
	}
	if len(rv) > 0 && compareVersion(av[0], rv[len(rv)-1]) >= 0 {
		return fmt.Errorf("%s 里最新的 %s 不比根文件最老的 %s 更旧", archiveName, av[0], rv[len(rv)-1])
	}
	return nil
}

func canonicalLink(lang string) string {
	if lang == langEN {
		return "> Earlier releases: [CHANGELOG-archive.en.md](CHANGELOG-archive.en.md).\n"
	}
	return "> 更早的版本见 [CHANGELOG-archive.md](CHANGELOG-archive.md)。\n"
}

func runArchive(args []string) error {
	fs := flag.NewFlagSet("archive", flag.ExitOnError)
	dir := fs.String("dir", ".", "仓库根")
	keep := fs.Int("keep", defaultKeep, "根文件保留的版本数")
	dry := fs.Bool("dry-run", false, "只报告将搬走哪些版本")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keep < 1 {
		return fmt.Errorf("-keep 至少为 1")
	}

	type pair struct {
		files
		root       *doc
		archiveDoc *doc
	}
	pairs := make([]*pair, 0, 2)
	for _, f := range langFiles() {
		root, err := parseDoc(filepath.Join(*dir, f.log), f.lang)
		if err != nil {
			return err
		}
		if err := validate(root); err != nil {
			return err
		}
		archive, err := loadArchive(filepath.Join(*dir, f.archive), f.lang)
		if err != nil {
			return err
		}
		pairs = append(pairs, &pair{files: f, root: root, archiveDoc: archive})
	}
	if err := sameVersions(pairs[0].root, pairs[1].root); err != nil {
		return err
	}

	n := len(versions(pairs[0].root))
	if n <= *keep {
		fmt.Printf("无需归档：根文件 %d 个版本，保留 %d 个\n", n, *keep)
		return nil
	}
	move := n - *keep

	if *dry {
		fmt.Printf("将归档 %d 个版本，根文件剩 %d 个\n", move, *keep)
		for _, s := range oldestSections(pairs[0].root, move) {
			fmt.Printf("  %s %s\n", s.name, s.date)
		}
		return nil
	}

	for _, p := range pairs {
		moved := oldestSections(p.root, move)
		p.root.head = p.root.head[:len(p.root.head)-move]
		p.root.link = canonicalLink(p.root.lang)

		if p.archiveDoc == nil {
			p.archiveDoc = &doc{
				path:   filepath.Join(*dir, p.archive),
				lang:   p.root.lang,
				prefix: archiveTitle(p.root.lang),
			}
		}
		p.archiveDoc.head = append(append([]section{}, moved...), p.archiveDoc.head...)

		if err := os.WriteFile(p.archiveDoc.path, []byte(p.archiveDoc.render()), 0o644); err != nil {
			return fmt.Errorf("写 %s：%w", p.archiveDoc.path, err)
		}
		if err := os.WriteFile(p.root.path, []byte(p.root.render()), 0o644); err != nil {
			return fmt.Errorf("写 %s：%w", p.root.path, err)
		}
	}

	fmt.Printf("已归档 %d 个版本，根文件剩 %d 个\n", move, *keep)
	return nil
}

func oldestSections(d *doc, n int) []section {
	return d.head[len(d.head)-n:]
}

func archiveTitle(lang string) string {
	if lang == langEN {
		return "# Changelog archive\n\n"
	}
	return "# 更新日志归档\n\n"
}

// files 是某一语言的三份文件。
type files struct {
	lang    string
	log     string
	archive string
}

func langFiles() []files {
	return []files{
		{lang: langZH, log: zhLogPath, archive: zhArchivePath},
		{lang: langEN, log: enLogPath, archive: enArchivePath},
	}
}

func runNotes(args []string) error {
	fs := flag.NewFlagSet("notes", flag.ExitOnError)
	version := fs.String("version", "", "版本标签，如 1.0.0")
	repo := fs.String("repo", "", "owner/name，相对链接要展开成这个仓库的绝对地址")
	dir := fs.String("dir", releasesDir, "发布说明目录")
	log := fs.String("log", zhLogPath, "更新日志，用来确认这一版确实记了")
	out := fs.String("out", "", "输出文件；留空打印到标准输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" {
		return fmt.Errorf("-version 必填")
	}
	if *repo == "" {
		return fmt.Errorf("-repo 必填：Release 页没有文件路径，相对链接要换成绝对地址")
	}

	// 发布说明的「完整变更」指向更新日志，两边版本对不上就说明有人漏改了一份。
	changed, err := parseDoc(*log, langZH)
	if err != nil {
		return err
	}
	found := slices.Contains(versions(changed), *version)
	if !found {
		return fmt.Errorf("%s 里没有 %s 这一版：先补更新日志再打标签", *log, *version)
	}

	src := filepath.Join(*dir, *version+".md")
	raw, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s 不存在：从 %s 的 TEMPLATE.md 复制一份再打标签", src, *dir)
		}
		return fmt.Errorf("读 %s：%w", src, err)
	}

	// -dir 只决定从哪里读发布说明；链接按仓库里的 releases/<version>.md 解析。
	body, err := expandReleaseLinks(string(raw), *repo, *version, path.Join(releasesDir, *version+".md"))
	if err != nil {
		return err
	}
	if *out == "" {
		fmt.Print(body)
		return nil
	}
	if err := os.WriteFile(*out, []byte(body), 0o644); err != nil {
		return fmt.Errorf("写 %s：%w", *out, err)
	}
	fmt.Printf("已写出 %s（%d 字节）\n", *out, len(body))
	return nil
}

// expandReleaseLinks 把发布说明里的相对链接展开成指向发布 tag 的绝对地址。
// Release 页没有文件路径可供解析，仓库里的 ../CHANGELOG.md 到那里会变成死链；
// 仓库内的源文件保留相对链接，发布出去的那份由这里改写。
func expandReleaseLinks(source, repo, ref, notesPath string) (string, error) {
	base := archiveRefBase + repo + "/blob/" + ref + "/"
	dir := path.Dir(path.Clean(strings.ReplaceAll(notesPath, `\`, "/")))

	var firstErr error
	expanded := notesLinkRE.ReplaceAllStringFunc(source, func(match string) string {
		if firstErr != nil {
			return match
		}
		parts := notesLinkRE.FindStringSubmatch(match)
		if len(parts) != 4 {
			firstErr = fmt.Errorf("无法解析发布说明链接：%s", match)
			return match
		}
		target := parts[2]
		if absoluteRE.MatchString(target) {
			return match
		}
		file, fragment, hasFragment := strings.Cut(target, "#")
		resolved := path.Clean(path.Join(dir, file))
		if resolved == ".." || strings.HasPrefix(resolved, "../") {
			firstErr = fmt.Errorf("发布说明链接越出仓库：%s", target)
			return match
		}
		suffix := ""
		if hasFragment {
			suffix = "#" + fragment
		}
		return parts[1] + base + resolved + suffix + parts[3]
	})
	if firstErr != nil {
		return "", firstErr
	}
	for _, parts := range notesLinkRE.FindAllStringSubmatch(expanded, -1) {
		if !absoluteRE.MatchString(parts[2]) {
			return "", fmt.Errorf("发布说明仍有未展开的相对链接：%s", parts[2])
		}
	}
	for _, kind := range []string{"blob", "tree"} {
		if strings.Contains(expanded, archiveRefBase+repo+"/"+kind+"/main/") {
			return "", fmt.Errorf("发布说明链接必须指向 %s，不能指向 main", ref)
		}
	}
	return expanded, nil
}

func compareVersion(a, b string) int {
	ca, pa := splitVersion(a)
	cb, pb := splitVersion(b)
	for i := range 3 {
		if ca[i] != cb[i] {
			if ca[i] < cb[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa == pb:
		return 0
	case pa == "":
		return 1
	case pb == "":
		return -1
	}
	return comparePrerelease(pa, pb)
}

func splitVersion(v string) ([3]int, string) {
	pre := ""
	if i := strings.IndexByte(v, '-'); i >= 0 {
		v, pre = v[:i], v[i+1:]
	}
	var out [3]int
	for i, part := range strings.SplitN(v, ".", 3) {
		n, _ := strconv.Atoi(part)
		out[i] = n
	}
	return out, pre
}

func comparePrerelease(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		an, aerr := strconv.Atoi(as[i])
		bn, berr := strconv.Atoi(bs[i])
		if aerr == nil && berr == nil {
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
			continue
		}
		if as[i] != bs[i] {
			if as[i] < bs[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(as) == len(bs):
		return 0
	case len(as) < len(bs):
		return -1
	}
	return 1
}
