package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"topodisc/internal/selftest"
	"topodisc/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "selftest":
		runSelftest(os.Args[2:])
	case "serve":
		runServe(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `topodisc — 网络拓扑自动发现与核对工具

用法:
  topodisc selftest [--json] [--loss 0.15] [--warmup 25s] [--converge 8s]
      固定种子生成多规模网络、注入全套故障，逐条比对推断结果与真实连线
  topodisc serve [--addr :8080] [--scale medium] [--seed 202] [--loss 0.15]
      启动内置模拟器并在网页上展示自动拓扑、连线核对与告警
`)
}

func runSelftest(args []string) {
	fs := flag.NewFlagSet("selftest", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "以 JSON 输出完整报告")
	loss := fs.Float64("loss", 0.15, "宣告报文随机丢包概率")
	warmup := fs.Duration("warmup", 25*time.Second, "带丢包运行时长")
	converge := fs.Duration("converge", 8*time.Second, "清零丢包后收敛时长")
	_ = fs.Parse(args)

	cfg := selftest.DefaultConfig()
	cfg.AnnounceLoss = *loss
	cfg.Warmup = *warmup
	cfg.Converge = *converge

	rep := selftest.Run(cfg)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Print(selftest.FormatText(rep))
	}
	if !rep.Passed || !rep.AllMisplugFound {
		os.Exit(1)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "监听地址")
	scale := fs.String("scale", "medium", "网络规模: small|medium|large")
	seed := fs.Int64("seed", 202, "随机种子")
	loss := fs.Float64("loss", 0.15, "宣告丢包概率")
	_ = fs.Parse(args)

	if err := web.Serve(*addr, *scale, *seed, *loss); err != nil {
		fmt.Fprintln(os.Stderr, "服务启动失败:", err)
		os.Exit(1)
	}
}
