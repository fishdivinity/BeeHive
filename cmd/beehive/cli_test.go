package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestParseCLIReadsGNUStyleFlags(t *testing.T) {
	opts, err := parseCLI([]string{"--listen", "127.0.0.1:9090", "-v"})
	if err != nil {
		t.Fatalf("parseCLI: %v", err)
	}
	if opts.listen != "127.0.0.1:9090" || !opts.showVersion || opts.showVersionJSON {
		t.Fatalf("opts = %+v", opts)
	}
	opts, err = parseCLI([]string{"--listen=:9000", "--version-json"})
	if err != nil {
		t.Fatalf("parseCLI with equals: %v", err)
	}
	if opts.listen != ":9000" || !opts.showVersionJSON || opts.showVersion {
		t.Fatalf("opts = %+v", opts)
	}
	opts, err = parseCLI([]string{"--help"})
	if err != nil || !opts.help {
		t.Fatalf("parseCLI(--help) = %+v, %v", opts, err)
	}
	opts, err = parseCLI(nil)
	if err != nil || opts.listen != ":8080" || opts.help || opts.showVersion || opts.showVersionJSON {
		t.Fatalf("parseCLI(nil) = %+v, %v", opts, err)
	}
}

func TestWriteUsage(t *testing.T) {
	var out bytes.Buffer
	writeUsage(&out)
	help := out.String()
	for _, want := range []string{"用法：beehive [选项]", "--listen <地址>", "-v, --version", "--version-json", "-h, --help", "LOG_LEVEL", "退出码"} {
		if !strings.Contains(help, want) {
			t.Errorf("help missing %q:\n%s", want, help)
		}
	}
	for _, removed := range []string{"\n  -listen", "\n  -version ", "\n  -version-json", "\n  -help"} {
		if strings.Contains(help, removed) {
			t.Errorf("help still advertises removed form %q:\n%s", removed, help)
		}
	}
}

func TestParseCLIRejectsOldFormsAndUnknownArgs(t *testing.T) {
	cases := [][]string{
		{"version"},
		{"sh"},
		{"-listen", ":9000"},
		{"-version"},
		{"-version-json"},
		{"-help"},
		{"--nope"},
		{"--v"},
		{"-l", ":9000"},
		{"-v", "extra"},
		{"--listen"},
		{"--listen="},
		{"--listen", "--version"},
	}
	for _, args := range cases {
		if _, err := parseCLI(args); !errors.Is(err, errUsage) {
			t.Errorf("parseCLI(%q) error = %v, want errUsage", args, err)
		}
	}
}
