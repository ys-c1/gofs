package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// summaryScenarios 定义汇总顺序与中文场景名。
var summaryScenarios = []struct {
	file string
	name string
}{
	{"naive", "naive 事故复现与线性诊断"},
	{"accept", "accept 50 万规模 SLO 验收"},
	{"coherence", "coherence 并发一致性"},
	{"long", "long 边界长期运行"},
}

// writeSummary 从报告目录里已有的 JSON 重新生成 SUMMARY.md。
func writeSummary(dir string) error {
	var reports []*Report
	for _, sc := range summaryScenarios {
		b, err := os.ReadFile(filepath.Join(dir, sc.file+".json"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		rep := &Report{}
		if err := json.Unmarshal(b, rep); err != nil {
			return fmt.Errorf("parse %s.json: %w", sc.file, err)
		}
		reports = append(reports, rep)
	}
	return writeSummaryFromReports(dir, reports)
}

// writeSummaryFromReports 把本次进程内的报告写成 Markdown 汇总。
func writeSummaryFromReports(dir string, reports []*Report) error {
	byScenario := make(map[string]*Report, len(reports))
	for _, rep := range reports {
		byScenario[rep.Scenario] = rep
	}
	var b strings.Builder
	b.WriteString("# bigdir 验收汇总\n\n")
	b.WriteString("题面要求：查找 ≤2ms、最长链 ≤40、内存 ≤128MB；并发创建删除节点号一致；500000 项边界长期运行不退化。\n\n")

	overall := true
	for _, sc := range summaryScenarios {
		rep := byScenario[sc.file]
		if rep == nil {
			fmt.Fprintf(&b, "## %s\n\n（未运行，缺少 %s.json）\n\n", sc.name, sc.file)
			continue
		}
		if !rep.Pass {
			overall = false
		}
		fmt.Fprintf(&b, "## %s（pass=%v，耗时 %.1fs）\n\n", sc.name, rep.Pass, rep.DurationS)
		b.WriteString("| 门 | 要求 | 实测 | 单位 | 阈值 | 类型 | 结果 |\n")
		b.WriteString("|---|---|---:|---|---|---|---|\n")
		for _, g := range rep.Gates {
			kind := "硬门"
			if !g.Hard {
				kind = "诊断"
			}
			result := "PASS"
			if !g.Pass {
				result = "FAIL"
			}
			req := strings.ReplaceAll(g.Requirement, "|", "/")
			thr := strings.ReplaceAll(g.Threshold, "|", "/")
			fmt.Fprintf(&b, "| %s | %s | %.4g | %s | %s | %s | %s |\n",
				g.Name, req, g.Measured, g.Unit, thr, kind, result)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 总判定\n\n")
	if overall {
		b.WriteString("全部已运行场景的硬门通过。\n")
	} else {
		b.WriteString("存在硬门失败，见上表 FAIL 行与对应 JSON。\n")
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "SUMMARY.md"), []byte(b.String()), 0o644); err != nil {
		return err
	}

	// 同时在 stdout 打印一份简表。
	fmt.Println("\n================ 验收总表 ================")
	names := make([]string, 0, len(reports))
	for _, rep := range reports {
		names = append(names, rep.Scenario)
	}
	sort.Strings(names)
	for _, name := range names {
		rep := byScenario[name]
		fmt.Printf("[%s] %s\n", map[bool]string{true: "PASS", false: "FAIL"}[rep.Pass], name)
		for _, g := range rep.Gates {
			if !g.Hard {
				continue
			}
			mark := "PASS"
			if !g.Pass {
				mark = "FAIL"
			}
			fmt.Printf("  [%s] %-42s measured=%.4g %-6s threshold=%s\n",
				mark, g.Name, g.Measured, g.Unit, g.Threshold)
		}
	}
	fmt.Printf("汇总已写入 %s\n", filepath.Join(dir, "SUMMARY.md"))
	return nil
}
