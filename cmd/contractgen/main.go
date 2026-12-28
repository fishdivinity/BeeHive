// Command contractgen 生成并校验线协议契约的 Go 常量表。
//
// 线协议的机器可读定义在 internal/contract/spec/contract.json。
// gen 把 spec 渲染成 Go 常量表，gen -check 校验生成物与 spec 是否一致。
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/fishdivinity/beehive/internal/contract"
)

const (
	usageHint   = "用法：contractgen gen [选项]"
	defaultSpec = "internal/contract/spec/contract.json"
	defaultOut  = "internal/contract"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usageHint)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "gen":
		err = runGen(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, usageHint)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n%s\n", os.Args[1], usageHint)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "contractgen:", err)
		os.Exit(1)
	}
}

func runGen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	specPath := fs.String("spec", defaultSpec, "spec.json 路径")
	outDir := fs.String("out", defaultOut, "生成目录")
	check := fs.Bool("check", false, "只校验，不写文件")
	if err := fs.Parse(args); err != nil {
		return err
	}
	data, err := os.ReadFile(*specPath)
	if err != nil {
		return fmt.Errorf("读取 %s：%w", *specPath, err)
	}
	spec, err := contract.Unmarshal(data)
	if err != nil {
		return err
	}
	if *check {
		problems, err := contract.Diff(spec, *outDir)
		if err != nil {
			return err
		}
		stale, err := contract.StaleFiles(*outDir)
		if err != nil {
			return err
		}
		if len(stale) > 0 {
			problems = append(problems, fmt.Sprintf("存在不再生成的产物：%v", stale))
		}
		if len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(os.Stderr, p)
			}
			fmt.Fprintln(os.Stderr, "contractgen: 生成物与 spec 不一致：重新运行 gen")
			os.Exit(1)
		}
		fmt.Println("生成物与 spec 一致")
		return nil
	}
	if err := contract.Write(spec, *outDir); err != nil {
		return err
	}
	fmt.Printf("已生成到 %s（%d 端点）\n", *outDir, len(spec.Endpoints))
	return nil
}
