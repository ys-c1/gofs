// Command bigdirverify 的入口：按场景运行验收、写 JSON 报告与汇总。
package main

import (
	"flag"
	"fmt"
	"os"
	"time"
)

func main() {
	scenario := flag.String("scenario", "all",
		"naive|accept|coherence|long|summary|all")
	duration := flag.Duration("duration", 15*time.Second,
		"coherence 与 long 场景的持续时长")
	reportDir := flag.String("report-dir", "reports/bigdir",
		"JSON 报告与 SUMMARY.md 输出目录")
	flag.Parse()

	switch *scenario {
	case "naive":
		runOne(runNaive(), *reportDir)
	case "accept":
		runOne(runAccept(), *reportDir)
	case "coherence":
		runOne(runCoherence(*duration), *reportDir)
	case "long":
		runOne(runLong(*duration), *reportDir)
	case "summary":
		if err := writeSummary(*reportDir); err != nil {
			fmt.Fprintln(os.Stderr, "summary:", err)
			os.Exit(1)
		}
	case "all":
		reports := []*Report{
			runNaive(),
			runAccept(),
			runCoherence(*duration),
			runLong(*duration),
		}
		allPass := true
		for _, rep := range reports {
			if err := rep.writeJSON(*reportDir); err != nil {
				fmt.Fprintln(os.Stderr, "write report:", err)
				os.Exit(1)
			}
			rep.printTable()
			if !rep.Pass {
				allPass = false
			}
		}
		if err := writeSummaryFromReports(*reportDir, reports); err != nil {
			fmt.Fprintln(os.Stderr, "summary:", err)
			os.Exit(1)
		}
		if !allPass {
			fmt.Println("\n==== 存在未通过硬门 ====")
			os.Exit(1)
		}
		fmt.Println("\n==== 全部硬门通过 ====")
	default:
		fmt.Fprintf(os.Stderr, "unknown scenario %q\n", *scenario)
		os.Exit(2)
	}
}

// runOne 运行单个场景：写 JSON、打印门表，硬门失败退出码 1。
func runOne(rep *Report, dir string) {
	if err := rep.writeJSON(dir); err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
		os.Exit(1)
	}
	rep.printTable()
	if err := writeSummary(dir); err != nil {
		fmt.Fprintln(os.Stderr, "summary:", err)
		os.Exit(1)
	}
	if !rep.Pass {
		fmt.Printf("\n==== 场景 %s 存在未通过硬门 ====\n", rep.Scenario)
		os.Exit(1)
	}
	fmt.Printf("\n---- %s: 全部硬门通过 ----\n", rep.Scenario)
}
