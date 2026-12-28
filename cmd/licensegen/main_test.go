package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEscapePath(t *testing.T) {
	cases := map[string]string{
		"github.com/gofiber/fiber/v3":   "github.com/gofiber/fiber/v3",
		"github.com/BurntSushi/toml":    "github.com/!burnt!sushi/toml",
		"github.com/Azure/azure-sdk/v2": "github.com/!azure/azure-sdk/v2",
		"github.com/mattn/go-colorable": "github.com/mattn/go-colorable",
	}
	for in, want := range cases {
		if got := escapePath(in); got != want {
			t.Errorf("escapePath(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// setupCache 造一个假模块缓存：两个模块，其中一个带 `// indirect` 注释。
func setupCache(t *testing.T) string {
	t.Helper()
	cache := t.TempDir()

	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(cache, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("建目录：%v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("写文件：%v", err)
		}
	}

	write("example.com/mit@v1.0.0/LICENSE", "MIT License\r\n\r\nCopyright (c) 2026 Someone\r\n\r\nPermission is hereby granted, free of charge\r\n")
	write("example.com/bsd@v2.3.4/LICENSE", "Copyright (c) 2026 Other\nRedistribution and use in source and binary forms\nNeither the name\n")
	write("example.com/bsd@v2.3.4/PATENTS", "Additional patent grant\n")
	return cache
}

func TestCollectReadsRequiresAndLicenses(t *testing.T) {
	cache := setupCache(t)
	t.Setenv("GOMODCACHE", cache)

	modFile := filepath.Join(t.TempDir(), "go.mod")
	goMod := "module example.com/main\n\ngo 1.26.0\n\nrequire example.com/mit v1.0.0\n\nrequire (\n" +
		"\texample.com/bsd v2.3.4 // indirect\n)\n"
	if err := os.WriteFile(modFile, []byte(goMod), 0o644); err != nil {
		t.Fatalf("写 go.mod：%v", err)
	}

	modules, err := collect(modFile)
	if err != nil {
		t.Fatalf("collect：%v", err)
	}
	if len(modules) != 2 {
		t.Fatalf("模块数 = %d，期望 2（带 // indirect 的也要收）", len(modules))
	}
	if modules[0].Path != "example.com/bsd" || modules[1].Path != "example.com/mit" {
		t.Fatalf("模块没有按路径排序：%+v", modules)
	}
	if got := len(modules[0].Files); got != 2 {
		t.Fatalf("BSD 模块应收到 LICENSE + PATENTS，实际 %d 个文件", got)
	}
	if family(modules[0]) != "BSD-3-Clause" {
		t.Fatalf("family = %q，期望 BSD-3-Clause", family(modules[0]))
	}
	if family(modules[1]) != "MIT" {
		t.Fatalf("family = %q，期望 MIT", family(modules[1]))
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	cache := setupCache(t)
	t.Setenv("GOMODCACHE", cache)
	modFile := filepath.Join(t.TempDir(), "go.mod")
	goMod := "module example.com/main\n\nrequire (\n\texample.com/mit v1.0.0\n\texample.com/bsd v2.3.4\n)\n"
	if err := os.WriteFile(modFile, []byte(goMod), 0o644); err != nil {
		t.Fatalf("写 go.mod：%v", err)
	}

	modules, err := collect(modFile)
	if err != nil {
		t.Fatalf("collect：%v", err)
	}
	first := render(modules)
	second := render(modules)
	if first != second {
		t.Fatal("两次渲染结果不同：-check 会在不同机器上抖动")
	}
	for _, want := range []string{"# 第三方依赖许可", "example.com/mit v1.0.0", "````text", "Copyright (c) 2026 Someone"} {
		if !strings.Contains(first, want) {
			t.Fatalf("生成物缺少 %q", want)
		}
	}
	if strings.Contains(first, "\r\n") {
		t.Fatal("生成物里还有 CRLF：跨平台会抖动")
	}
}

func TestCollectRejectsUnknownModule(t *testing.T) {
	t.Setenv("GOMODCACHE", t.TempDir())
	modFile := filepath.Join(t.TempDir(), "go.mod")
	if err := os.WriteFile(modFile, []byte("module m\n\nrequire example.com/absent v1.0.0\n"), 0o644); err != nil {
		t.Fatalf("写 go.mod：%v", err)
	}
	if _, err := collect(modFile); err == nil {
		t.Fatal("模块缓存里没有该模块时应当报错，而不是静默跳过")
	}
}

// TestFamilyUsesPrimaryLicense 锁住「附件不参与分类」：BSD 包里内嵌公共领域代码时，
// 整包仍应按主许可标成 BSD，而不是被附件里的 public domain 带走。
func TestFamilyUsesPrimaryLicense(t *testing.T) {
	mod := module{Path: "example.com/x", Version: "v1.0.0", Files: []licenseFile{
		{Name: "LICENSE", Body: "Copyright (c) 2026 X\nRedistribution and use in source and binary forms\nNeither the name\n"},
		{Name: "LICENSE-3RD-PARTY.md", Body: "SQLite Is Public Domain\n"},
	}}
	if got := family(mod); got != "BSD-3-Clause" {
		t.Fatalf("family = %q，期望 BSD-3-Clause", got)
	}
}

// TestFamilyListsMultiple 锁住多许可包：主文件里既有 BSD 又有 Apache 与 MIT 时要全列。
func TestFamilyListsMultiple(t *testing.T) {
	mod := module{Path: "example.com/multi", Version: "v1.0.0", Files: []licenseFile{
		{Name: "LICENSE", Body: "Redistribution and use in source and binary forms\nNeither the name\n\n" +
			"Apache License\n\nPermission is hereby granted, free of charge\n"},
	}}
	if got := family(mod); got != "Apache-2.0 + BSD-3-Clause + MIT" {
		t.Fatalf("family = %q，期望 Apache-2.0 + BSD-3-Clause + MIT", got)
	}
}
