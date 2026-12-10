package main

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"time"

	"gofs/internal/defrag"
)

// runAccept 跑修复引擎的完整验收：
//  1. 题面校准布局上的真实引擎整理（碎片度/搬迁字节/停止原因）；
//  2. 三组延迟模型（基线校准 / naive 对照 / smart 硬门 + 耗时比）；
//  3. 真实 goroutine + 真实字节面的并发读一致性；
//  4. 进程峰值 RSS ≤ 400MB。
func runAccept(jsonPath string) int {
	// 给 Go 堆设软上限，配合 RSS 硬门，防止验收进程自身失控。
	debug.SetMemoryLimit(350 << 20)

	cfg := defrag.DefaultStoryConfig()
	st := defrag.BuildStory(cfg)

	dir := defrag.NewDirectory()
	for _, s := range st.Segments {
		if err := dir.Add(s); err != nil {
			fmt.Fprintf(os.Stderr, "装载场景失败: %v\n", err)
			return 2
		}
	}
	alloc := defrag.NewAllocator(st.DeviceTotal, st.Extents)
	eng := defrag.NewEngine(dir, alloc, defrag.Config{
		UnitBytes:    cfg.UnitBytes,
		StartDegree:  cfg.StartDegree,
		StopDegree:   cfg.StopDegree,
		BudgetBytes:  cfg.BudgetBytes,
		PackUnits:    512,
		QuantumBytes: 1 << 20,
		Mover:        &defrag.ModelMover{},
		EventSink:    nil,
	})

	rep, err := eng.Compact(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "引擎整理失败: %v\n", err)
		return 2
	}

	// 延迟模型：用全量计划规模（最保守的时长口径）。
	scopeBytes := st.TotalLive * cfg.UnitBytes
	idleCfg, naiveCfg, smartCfg, baseCfg := defrag.StoryLatencyConfig(scopeBytes)
	idle := defrag.SimulateLatency(idleCfg)
	naive := defrag.SimulateLatency(naiveCfg)
	smart := defrag.SimulateLatency(smartCfg)
	base := defrag.SimulateLatency(baseCfg)
	ratio := defrag.DurationRatio(smart, base)

	// 真实并发一致性阶段。
	live := runLiveConsistency()

	mem := defrag.ReadMemStats()
	peakRSS := defrag.PeakRSSBytes()
	curRSS := defrag.CurrentRSSBytes()

	r := newReport("accept-sla", map[string]any{
		"story": map[string]any{
			"segments": cfg.SegmentCount, "unitBytes": cfg.UnitBytes,
			"totalUnits": cfg.TotalUnits, "incidentMoves": cfg.IncidentMoves,
			"budgetBytes": cfg.BudgetBytes, "stopDegree": cfg.StopDegree,
		},
		"latencyModel": map[string]any{
			"readRatePerSec": smartCfg.ReadRatePerSec, "reads": smartCfg.Reads,
			"quantumBytes": smartCfg.QuantumBytes, "bandwidthBytesPerSec": smartCfg.BandwidthBytesPerSec,
			"yieldGapNs": smartCfg.YieldGapNS, "scopeLiveBytes": scopeBytes,
			"note": "确定性单设备排队模型；基线按题面 p99≈4ms 校准，" +
				"smart=1MiB 量子+读优先+量子间退让；一致性由真实拷贝/并发测试保证",
		},
		"goMemoryLimitBytes": 350 << 20,
	})
	r.Metrics["engine"] = rep
	r.Metrics["latency"] = map[string]any{
		"idleP99Ns": idle.P99NS, "idleP99": time.Duration(idle.P99NS).String(),
		"naiveP99Ns": naive.P99NS, "naiveP99": time.Duration(naive.P99NS).String(),
		"smartP99Ns": smart.P99NS, "smartP99": time.Duration(smart.P99NS).String(),
		"smartP999Ns": smart.P999NS, "smartMaxNs": smart.MaxNS,
		"baselineMakespanNs": base.MigrationMakespanNS,
		"smartMakespanNs":    smart.MigrationMakespanNS,
		"durationRatio":      ratio,
		"smartMaxQueue":      smart.MaxQueue,
	}
	r.Metrics["liveConcurrency"] = live
	r.Metrics["memory"] = map[string]any{
		"peakRSSBytes": peakRSS, "peakRSSMB": float64(peakRSS) / (1 << 20),
		"currentRSSBytes": curRSS, "currentRSSMB": float64(curRSS) / (1 << 20),
		"heapAllocBytes": mem.HeapAllocBytes, "sysBytes": mem.SysBytes,
		"numGoroutine": mem.NumGoroutine,
	}

	idleP99 := time.Duration(idle.P99NS)
	naiveP99 := time.Duration(naive.P99NS)
	smartP99 := time.Duration(smart.P99NS)
	const gb = 1 << 30

	r.Gates = []Gate{
		makeGate("start-frag-008", "启动碎片度=0.08", "≈ 0.0800", fmt.Sprintf("%.5f", rep.DegreeBefore),
			absFloat(rep.DegreeBefore-0.08) < 1e-9, true, "题面场景校准"),
		makeGate("final-frag-lt-005", "整理后碎片度 < 0.05", "< 0.05", fmt.Sprintf("%.5f", rep.DegreeAfter),
			rep.DegreeAfter < 0.05, true, fmt.Sprintf("停止原因=%s，%d 批 %d 段", rep.StopReason, rep.Batches, rep.Moves)),
		makeGate("moved-bytes-le-20gb", "搬迁字节 ≤ 20GB", "≤ 20.00 GiB",
			fmt.Sprintf("%.2f GiB", float64(rep.MovedBytes)/gb), rep.MovedBytes <= 20*gb, true,
			fmt.Sprintf("实际搬迁 %d 单位（1 单位=1MiB），预算 %d", rep.MovedUnits, cfg.BudgetBytes/cfg.UnitBytes)),
		makeGate("engine-stop-target", "引擎因达到碎片目标正常停止", "degree-target", rep.StopReason,
			rep.StopReason == "degree-target", true, "预算/无空间等异常停止会在此暴露"),
		makeGate("baseline-p99-calibrated", "无整理基线 p99 校准到题面 4ms", "3–6ms", idleP99.String(),
			idleP99 >= 3*time.Millisecond && idleP99 <= 6*time.Millisecond, true,
			"校准混合服务分布 + Poisson 读流，确定性种子 23"),
		makeGate("smart-p99-le-12ms", "整理期间读 p99 ≤ 12ms", "≤ 12ms", smartP99.String(),
			smartP99 <= 12*time.Millisecond, true,
			fmt.Sprintf("1MiB 量子 + 读优先调度 + AIMD 退让；naive 对照=%s", naiveP99)),
		makeGate("smart-much-better-than-naive", "智能策略相对故障对照显著降尾延迟", "smart p99 < naive/4",
			fmt.Sprintf("smart=%s naive=%s", smartP99, naiveP99),
			smartP99*4 < naiveP99, true, "量化调度策略的修复效果"),
		makeGate("duration-ratio-le-1_5", "整理耗时 ≤ 基线 1.5 倍", "ratio ≤ 1.5", fmt.Sprintf("%.3f", ratio),
			ratio <= 1.5, true,
			fmt.Sprintf("在线调度 makespan=%s / 最大吞吐基线=%s", time.Duration(smart.MigrationMakespanNS), time.Duration(base.MigrationMakespanNS))),
		makeGate("naive-control-reproduced", "故障对照复现约 150ms 尾延迟", "80–220ms", naiveP99.String(),
			naiveP99 >= 80*time.Millisecond && naiveP99 <= 220*time.Millisecond, false,
			"诊断对照项（非修复门）：证明模型与题面症状同量级"),
		makeGate("live-reads-consistent", "并发整理时读到的内容一致", "bad=0 且 readErr=0",
			fmt.Sprintf("reads=%d bad=%d readErr=%d", live.Reads, live.BadReads, live.ReadErrors),
			live.BadReads == 0 && live.ReadErrors == 0, true,
			fmt.Sprintf("%d 读者 × %d 次真实 CRC 核对 + 静止全量回读 %d 段；真实读 p99=%s",
				8, 500, live.Segments, live.RealReadP99)),
		makeGate("live-compaction-single-flight", "并发整理调用全部成功且单飞", "compErr=0 且 RunID 一致",
			fmt.Sprintf("compactors=%d runs=%d errs=%d runId=%d", live.Compactors, live.CompactorRuns, live.CompactorErrs, live.RunID),
			live.CompactorErrs == 0 && live.CompactorRuns == int64(live.Compactors), true,
			"3 个并发 Compact 调用共享同一次运行报告（包级 TestCompactSingleFlight 另有计数证明）"),
		makeGate("process-rss-le-400mb", "验收进程峰值内存 ≤ 400MB", "≤ 400 MB",
			fmt.Sprintf("peak=%.1f MB current=%.1f MB", float64(peakRSS)/(1<<20), float64(curRSS)/(1<<20)),
			peakRSS > 0 && peakRSS <= 400<<20, true,
			fmt.Sprintf("HeapAlloc=%.1fMB Sys=%.1fMB goroutines=%d；拷贝缓冲上限 1MiB、元数据规模 O(段数)",
				float64(mem.HeapAllocBytes)/(1<<20), float64(mem.SysBytes)/(1<<20), mem.NumGoroutine)),
	}

	printGates(r)
	if err := writeReport(jsonPath, r); err != nil {
		fmt.Fprintf(os.Stderr, "写报告失败: %v\n", err)
		return 2
	}
	fmt.Printf("报告已写入 %s\n", jsonPath)
	for _, g := range r.Gates {
		if g.Hard && !g.Pass {
			fmt.Printf("accept 硬门未通过: %s (%s)\n", g.ID, g.Measured)
			return 1
		}
	}
	fmt.Println("accept 全部硬门通过")
	return 0
}
