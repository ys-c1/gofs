package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// runGate 读取各场景 JSON，汇总硬门并渲染 SUMMARY.md；
// 任一硬门失败返回 1。
func runGate(summaryPath string, paths []string) int {
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "gate 需要至少一个报告 JSON 路径")
		return 2
	}
	var reports []*ReportFile
	var hardTotal, hardFailCount int
	var lines []string
	lines = append(lines, "# 在线碎片整理验收汇总（internal/defrag / cmd/defragcheck）", "")
	lines = append(lines, fmt.Sprintf("任务 UID：`%s`　生成时间：%s", taskUID, time.Now().Format("2006-01-02 15:04:05 MST")))
	lines = append(lines, "")
	lines = append(lines, "判定规则：每份报告的全部硬门（Hard=true）通过才算该场景通过；阈值全部直接取自题面（p99≤12ms、碎片度<0.05、搬迁≤20GB、耗时≤基线1.5倍、内存≤400MB、并发一致、边界长期不异常）。")
	lines = append(lines, "")

	overall := true
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取报告 %s 失败: %v\n", p, err)
			return 2
		}
		var rf ReportFile
		if err := json.Unmarshal(b, &rf); err != nil {
			fmt.Fprintf(os.Stderr, "解析报告 %s 失败: %v\n", p, err)
			return 2
		}
		reports = append(reports, &rf)
		bad := hardFailed(&rf)
		if len(bad) > 0 {
			overall = false
		}
		lines = append(lines, fmt.Sprintf("## 场景：%s（%s）", rf.Scenario, filepath.Base(p)))
		lines = append(lines, "")
		lines = append(lines, "| 门 | 要求 | 实测 | 结果 | 说明 |")
		lines = append(lines, "|---|---|---|---|---|")
		for _, g := range rf.Gates {
			hardTotal++
			mark := "✅ PASS"
			if !g.Pass {
				mark = "❌ FAIL"
				if g.Hard {
					hardFailCount++
				}
			}
			tag := ""
			if g.Hard {
				tag = "硬门"
			} else {
				tag = "诊断"
			}
			detail := strings.ReplaceAll(g.Detail, "\n", " ")
			if len(detail) > 160 {
				detail = detail[:157] + "..."
			}
			lines = append(lines, fmt.Sprintf("| %s（%s） | %s | %s | %s | %s |",
				g.Name, tag, g.Required, g.Measured, mark, detail))
		}
		lines = append(lines, "")
	}

	lines = append(lines, "## 运行环境", "")
	if len(reports) > 0 {
		h := reports[0].Host
		lines = append(lines, fmt.Sprintf("- Go：%s；GOOS=%s GOARCH=%s；CPU=%d 核", h.GoVersion, h.Goos, h.Goarch, h.NumCPU))
	}
	lines = append(lines, "")
	if overall {
		lines = append(lines, fmt.Sprintf("## 结论：全部硬门通过 ✅（硬门 %d 项，失败 0）", hardTotal))
		lines = append(lines, "")
		lines = append(lines, "交付内容：`internal/defrag` 在线整理引擎（布局/碎片度、打包规划、版本化映射与读者排空、")
		lines = append(lines, "单飞并发、字节预算、量子限速与 AIMD、确定性延迟排队模型、故障对照策略、边界滞回循环、")
		lines = append(lines, "真实字节搬运器与内存统计）；`cmd/defragcheck` 四场景验收；`scripts/verify_defrag.sh` 一键流水线。")
	} else {
		lines = append(lines, fmt.Sprintf("## 结论：存在未通过硬门 ❌（硬门 %d 项，失败 %d）", hardTotal, hardFailCount))
	}
	lines = append(lines, "")

	if summaryPath != "" {
		if err := os.MkdirAll(filepath.Dir(summaryPath), 0o755); err != nil {
			return 2
		}
		if err := os.WriteFile(summaryPath, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "写汇总失败: %v\n", err)
			return 2
		}
		fmt.Printf("汇总已写入 %s\n", summaryPath)
	}

	// 控制台也打印一行总判定。
	if overall {
		fmt.Printf("GATE PASS：%d 份报告的全部硬门通过\n", len(reports))
		return 0
	}
	fmt.Printf("GATE FAIL：硬门失败 %d 项\n", hardFailCount)
	return 1
}
