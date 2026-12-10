package main

import (
	"fmt"
	"os"
	"time"

	"gofs/internal/defrag"
)

// runNaive 跑故障对照策略：用题面校准布局复现“0.08 触发、搬 1200 段后
// 碎片度反升到 0.12、读 p99 恶化到约 150ms”。这里的硬门判定的是
// “故障现象被如实复现”，不是要求故障实现达标。
func runNaive(jsonPath string, moves int) int {
	cfg := defrag.DefaultStoryConfig()
	st := defrag.BuildStory(cfg)

	f0 := defrag.Fragmentation(defrag.CoalesceExtents(st.Extents))
	after, appended := defrag.NaiveRelocatePathology(st.Extents, moves)
	f1 := defrag.Fragmentation(defrag.CoalesceExtents(after))

	_, naiveCfg, _, _ := defrag.StoryLatencyConfig(st.TotalLive * cfg.UnitBytes)
	naiveCfg.NaiveMoves = moves
	lr := defrag.SimulateLatency(naiveCfg)
	p99 := time.Duration(lr.P99NS)

	r := newReport("naive-reproduction", map[string]any{
		"segments":      cfg.SegmentCount,
		"incidentMoves": moves,
		"unitBytes":     cfg.UnitBytes,
		"seed":          naiveCfg.Seed,
	})
	r.Metrics["fragmentationBefore"] = f0
	r.Metrics["fragmentationAfter"] = f1
	r.Metrics["appendedUnits"] = appended
	r.Metrics["appendedBytes"] = appended * cfg.UnitBytes
	r.Metrics["naiveReadP99Ns"] = lr.P99NS
	r.Metrics["naiveReadP99"] = p99.String()
	r.Metrics["naiveReadP999"] = time.Duration(lr.P999NS).String()
	r.Metrics["naiveMaxQueue"] = lr.MaxQueue

	r.Gates = []Gate{
		makeGate("naive-moves", "搬迁段数恰为 1200", "== 1200", fmt.Sprintf("%d", moves), moves == 1200, true,
			"对照策略按题面搬迁 1200 个最短中间段"),
		makeGate("naive-frag-start", "初始碎片度校准为 0.08", "≈ 0.0800", fmt.Sprintf("%.5f", f0),
			absFloat(f0-0.08) < 1e-9, true, "1600 段 / 总长 20000 单位"),
		makeGate("naive-frag-rise", "搬迁后碎片度反升", "> 0.10 且 > 初始×1.3", fmt.Sprintf("%.5f", f1),
			f1 >= 0.115 && f1 <= 0.125 && f1 > f0*1.3, true,
			"只复制不回收：游程数 1600→2800，总长 20000→23333，得 0.1200"),
		makeGate("naive-p99-pathology", "整理期读 p99 复现 150ms 级恶化", "≥ 80ms（题面 150ms）", p99.String(),
			p99 >= 80*time.Millisecond && p99 <= 250*time.Millisecond, true,
			fmt.Sprintf("整段大 I/O 背靠背 FIFO 争用，仿真 p99=%s（题面观测 4ms→150ms）", p99)),
	}

	printGates(r)
	if err := writeReport(jsonPath, r); err != nil {
		fmt.Fprintf(os.Stderr, "写报告失败: %v\n", err)
		return 2
	}
	fmt.Printf("报告已写入 %s\n", jsonPath)
	for _, g := range r.Gates {
		if g.Hard && !g.Pass {
			fmt.Printf("naive 复现门未通过: %s\n", g.ID)
			return 1
		}
	}
	fmt.Println("naive 故障复现完成：题面三个症状（碎片反升、p99 恶化、1200 段）均已复现")
	return 0
}

func absFloat(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
