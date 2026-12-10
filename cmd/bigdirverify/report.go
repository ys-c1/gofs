// Command bigdirverify 是 internal/bigdir 的题面验收程序：
// naive 复现事故基线与链长-延迟线性关系，accept 核对 50 万规模的
// 2ms/40 链/128MB 硬门，coherence 做并发创建删除一致性，long 在
// 50 万边界上做窗口化长期 churn。每个场景写出 JSON 报告并打印门表，
// 任一硬门失败以非零退出码结束。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"
)

// Gate 是一条验收门。Hard=true 的门失败会让场景与进程判定失败。
type Gate struct {
	Name        string  `json:"name"`
	Requirement string  `json:"requirement"`
	Threshold   string  `json:"threshold"`
	Measured    float64 `json:"measured"`
	Unit        string  `json:"unit"`
	Pass        bool    `json:"pass"`
	Hard        bool    `json:"hard"`
	Detail      string  `json:"detail,omitempty"`
}

// Report 是一个场景的完整结果。
type Report struct {
	Scenario  string         `json:"scenario"`
	StartedAt string         `json:"started_at"`
	DurationS float64        `json:"duration_s"`
	Host      map[string]any `json:"host"`
	Config    map[string]any `json:"config,omitempty"`
	Gates     []Gate         `json:"gates"`
	Pass      bool           `json:"pass"`
}

func newReport(scenario string, cfg map[string]any) *Report {
	return &Report{
		Scenario:  scenario,
		StartedAt: time.Now().Format(time.RFC3339),
		Host:      hostInfo(),
		Config:    cfg,
	}
}

func (r *Report) add(g Gate) {
	r.Gates = append(r.Gates, g)
}

func (r *Report) finalize(elapsed time.Duration) {
	r.DurationS = elapsed.Seconds()
	r.Pass = true
	for _, g := range r.Gates {
		if g.Hard && !g.Pass {
			r.Pass = false
		}
	}
}

// writeJSON 把报告写到 reportDir/<scenario>.json。
func (r *Report) writeJSON(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, r.Scenario+".json"), b, 0o644)
}

// printTable 打印与验收日志同风格的门表。
func (r *Report) printTable() {
	fmt.Printf("\n==== scenario=%s pass=%v 耗时=%.2fs ====\n", r.Scenario, r.Pass, r.DurationS)
	for _, g := range r.Gates {
		mark := "PASS"
		if !g.Pass {
			mark = "FAIL"
		}
		hard := "诊断"
		if g.Hard {
			hard = "硬门"
		}
		fmt.Printf("[%s][%s] %-42s measured=%-12.4f %-8s threshold=%s",
			mark, hard, g.Name, g.Measured, g.Unit, g.Threshold)
		if g.Detail != "" {
			fmt.Printf("  %s", g.Detail)
		}
		fmt.Println()
	}
}

// percentile 返回已排序时长切片的分位值。
func percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * q)
	return sorted[idx]
}

func sortedDurations(ds []time.Duration) []time.Duration {
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	return ds
}

// hostInfo 收集与性能判定相关的机器信息。
func hostInfo() map[string]any {
	info := map[string]any{
		"go_version": runtime.Version(),
		"cpus":       runtime.NumCPU(),
		"goarch":     runtime.GOARCH,
		"os":         runtime.GOOS,
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total, avail int64
		for _, line := range splitLines(string(b)) {
			var v int64
			if _, err := fmt.Sscanf(line, "MemTotal: %d kB", &v); err == nil {
				total = v
			}
			if _, err := fmt.Sscanf(line, "MemAvailable: %d kB", &v); err == nil {
				avail = v
			}
		}
		if total > 0 {
			info["mem_total_mb"] = total / 1024
		}
		if avail > 0 {
			info["mem_available_mb_at_start"] = avail / 1024
		}
	}
	return info
}

func splitLines(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		if c == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
