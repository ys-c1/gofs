// Command defragcheck 是 internal/defrag 的验收工具：把题面的全部硬性
// 指标（整理期间读 p99≤12ms、碎片度降到 0.05 以下、搬迁≤20GB、
// 并发读到的内容一致、耗时≤基线 1.5 倍、内存≤400MB、碎片边界长期
// 运行不异常）跑成可复现的场景并输出 JSON 与汇总 Markdown。
//
// 四个子命令对应验收流水线的四个进程（内存测量互不污染）：
//
//	naive   故障策略对照：复现 0.08→0.12、p99 4ms→约150ms
//	accept  修复引擎：题面 SLO 硬门 + 真实并发读一致性 + 内存门
//	long    碎片边界 60 周期滞回/churn 长稳
//	gate    汇总三份 JSON，渲染 reports/defrag/SUMMARY.md，硬门失败退出 1
//
// 一键脚本：scripts/verify_defrag.sh。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Gate 是一项验收闸门结果。Hard=true 的闸门失败会让 gate 总判定失败。
type Gate struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Required string `json:"required"`
	Measured string `json:"measured"`
	Pass     bool   `json:"pass"`
	Hard     bool   `json:"hard"`
	Detail   string `json:"detail,omitempty"`
}

// HostInfo 记录运行环境，便于报告复现。
type HostInfo struct {
	GoVersion string `json:"goVersion"`
	Goarch    string `json:"goarch"`
	Goos      string `json:"goos"`
	NumCPU    int    `json:"numCPU"`
}

// ReportFile 是每个子命令写出的 JSON 信封。
type ReportFile struct {
	Tool        string         `json:"tool"`
	UID         string         `json:"uid"`
	Scenario    string         `json:"scenario"`
	GeneratedAt string         `json:"generatedAt"`
	Host        HostInfo       `json:"host"`
	Config      any            `json:"config"`
	Metrics     map[string]any `json:"metrics"`
	Gates       []Gate         `json:"gates"`
}

const taskUID = "reczz28juXWUWyYN"

func newReport(scenario string, cfg any) *ReportFile {
	return &ReportFile{
		Tool:        "gofs/internal/defrag cmd/defragcheck",
		UID:         taskUID,
		Scenario:    scenario,
		GeneratedAt: time.Now().Format(time.RFC3339),
		Host: HostInfo{
			GoVersion: runtime.Version(), Goarch: runtime.GOARCH,
			Goos: runtime.GOOS, NumCPU: runtime.NumCPU(),
		},
		Config:  cfg,
		Metrics: map[string]any{},
	}
}

func makeGate(id, name, required, measured string, pass, hard bool, detail string) Gate {
	return Gate{ID: id, Name: name, Required: required, Measured: measured, Pass: pass, Hard: hard, Detail: detail}
}

func writeReport(path string, r *ReportFile) error {
	if path == "" {
		return fmt.Errorf("未指定 --json 输出路径")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// printGates 把闸门结果打到 stdout（verify 脚本 tee 到 .log）。
func printGates(r *ReportFile) {
	fmt.Printf("\n== 场景 %s ==\n", r.Scenario)
	for _, g := range r.Gates {
		mark := "PASS"
		if !g.Pass {
			mark = "FAIL"
		}
		hard := ""
		if g.Hard {
			hard = " [硬门]"
		}
		fmt.Printf("  [%s]%s %-38s 要求=%-28s 实测=%s\n", mark, hard, g.Name, g.Required, g.Measured)
		if g.Detail != "" {
			fmt.Printf("         %s\n", g.Detail)
		}
	}
}

func hardFailed(r *ReportFile) []Gate {
	var bad []Gate
	for _, g := range r.Gates {
		if g.Hard && !g.Pass {
			bad = append(bad, g)
		}
	}
	return bad
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: defragcheck <naive|accept|long|gate> [flags]")
	fmt.Fprintln(os.Stderr, "  naive   故障策略对照复现")
	fmt.Fprintln(os.Stderr, "  accept  修复引擎 SLO 硬门 + 并发一致性 + 内存")
	fmt.Fprintln(os.Stderr, "  long    碎片边界长期运行")
	fmt.Fprintln(os.Stderr, "  gate    汇总 JSON 并生成 SUMMARY.md")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	code := 0
	switch os.Args[1] {
	case "naive":
		fs := flag.NewFlagSet("naive", flag.ExitOnError)
		jsonPath := fs.String("json", "reports/defrag/naive.json", "报告 JSON 路径")
		moves := fs.Int("moves", 1200, "故障策略搬迁段数")
		_ = fs.Parse(os.Args[2:])
		code = runNaive(*jsonPath, *moves)
	case "accept":
		fs := flag.NewFlagSet("accept", flag.ExitOnError)
		jsonPath := fs.String("json", "reports/defrag/accept.json", "报告 JSON 路径")
		_ = fs.Parse(os.Args[2:])
		code = runAccept(*jsonPath)
	case "long":
		fs := flag.NewFlagSet("long", flag.ExitOnError)
		jsonPath := fs.String("json", "reports/defrag/long.json", "报告 JSON 路径")
		cycles := fs.Int("cycles", 60, "边界循环周期数")
		add := fs.Int("add", 120, "每周期注入的短段数")
		remove := fs.Int("remove", 24, "每周期删除的未打包段数")
		_ = fs.Parse(os.Args[2:])
		code = runLong(*jsonPath, *cycles, *add, *remove)
	case "gate":
		fs := flag.NewFlagSet("gate", flag.ExitOnError)
		summary := fs.String("summary", "reports/defrag/SUMMARY.md", "汇总 Markdown 路径")
		_ = fs.Parse(os.Args[2:])
		code = runGate(*summary, fs.Args())
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		usage()
		code = 2
	}
	os.Exit(code)
}
