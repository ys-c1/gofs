package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"time"

	"gofs/internal/defrag"
)

type rssSample struct {
	Cycle      int    `json:"cycle"`
	RSSBytes   int64  `json:"rssBytes"`
	HeapAlloc  uint64 `json:"heapAllocBytes"`
	Goroutines int    `json:"goroutines"`
}

// runLong 在题面布局上跑 cycles 个“churn → 滞回判定 → 必要时整理”周期，
// 每 4 周期采样 RSS/goroutine，验证碎片边界附近长期运行不抖动、不异常、
// 内存不漂、goroutine 不泄漏。
func runLong(jsonPath string, cycles, addPerCycle, removePerCycle int) int {
	if cycles <= 0 {
		cycles = 60
	}
	st := defrag.BuildStory(defrag.DefaultStoryConfig())
	dir := defrag.NewDirectory()
	for _, s := range st.Segments {
		if err := dir.Add(s); err != nil {
			fmt.Fprintf(os.Stderr, "装载场景失败: %v\n", err)
			return 2
		}
	}
	alloc := defrag.NewAllocator(st.DeviceTotal, st.Extents)
	eng := defrag.NewEngine(dir, alloc, defrag.Config{
		UnitBytes:    st.Config.UnitBytes,
		StartDegree:  st.Config.StartDegree,
		StopDegree:   st.Config.StopDegree,
		BudgetBytes:  st.Config.BudgetBytes,
		PackUnits:    512,
		QuantumBytes: 1 << 20,
		Mover:        &defrag.ModelMover{},
	})
	churn := defrag.NewChurner(eng, addPerCycle, removePerCycle)

	initialMem := defrag.ReadMemStats()
	var samples []rssSample
	churnCb := func(c int) error {
		if err := churn.Cycle(c); err != nil {
			return err
		}
		if c%4 == 0 {
			m := defrag.ReadMemStats()
			samples = append(samples, rssSample{
				Cycle: c, RSSBytes: defrag.CurrentRSSBytes(),
				HeapAlloc: m.HeapAllocBytes, Goroutines: m.NumGoroutine,
			})
		}
		return nil
	}

	t0 := time.Now()
	lr, err := eng.RunBoundaryLoop(context.Background(), cycles, churnCb, defrag.DefaultHysteresis())
	elapsed := time.Since(t0)
	peakRSS := defrag.PeakRSSBytes()
	finalMem := defrag.ReadMemStats()

	r := newReport("long-boundary-soak", map[string]any{
		"cycles": cycles, "addPerCycle": addPerCycle, "removePerCycle": removePerCycle,
		"hysteresis": map[string]float64{"start": 0.08, "stop": 0.045},
	})
	r.Metrics["loop"] = lr
	r.Metrics["elapsed"] = elapsed.String()
	r.Metrics["rssSamples"] = samples
	r.Metrics["memory"] = map[string]any{
		"peakRSSBytes": peakRSS, "peakRSSMB": float64(peakRSS) / (1 << 20),
		"initialGoroutines": initialMem.NumGoroutine,
		"finalGoroutines":   finalMem.NumGoroutine,
		"initialHeapAlloc":  initialMem.HeapAllocBytes,
		"finalHeapAlloc":    finalMem.HeapAllocBytes,
	}

	// RSS 漂移：后 1/3 采样中位数 / 前 1/3 采样中位数。
	drift := 0.0
	if len(samples) >= 6 {
		third := len(samples) / 3
		first := rssMedian(samples[:third])
		last := rssMedian(samples[len(samples)-third:])
		if first > 0 {
			drift = float64(last) / float64(first)
		}
	}

	var runCycles, converged, noSpace, budgetStops int
	for _, c := range lr.CyclesLog {
		if c.Action == "run" {
			runCycles++
			if c.StopReason == "no-space" {
				noSpace++
			}
			if c.StopReason == "budget" {
				budgetStops++
			}
			if c.StopReason == "degree-target" && c.DegreeAfter <= 0.045+1e-9 {
				converged++
			}
		}
	}
	goroutineDelta := finalMem.NumGoroutine - initialMem.NumGoroutine

	r.Gates = []Gate{
		makeGate("long-cycles-completed", "跑满约定周期且无错误", fmt.Sprintf("%d 周期", cycles),
			fmt.Sprintf("cycles=%d err=%v", lr.Cycles, err), err == nil && lr.Cycles == cycles, true,
			elapsed.String()),
		makeGate("long-runs-converged", "每次触发整理都回到停止线以下", "全部 run 收敛",
			fmt.Sprintf("runs=%d converged=%d noSpace=%d", runCycles, converged, noSpace),
			err == nil && runCycles > 0 && converged == runCycles && noSpace == 0, true,
			"滞回控制器只在 degree≥0.08 启动，每轮以 degree≤0.045 结束"),
		makeGate("long-hysteresis-exercised", "边界带内存在跳过、阈值外存在触发", "runs≥2 且 skips≥10",
			fmt.Sprintf("runs=%d skips=%d", lr.Runs, lr.Skips), lr.Runs >= 2 && lr.Skips >= 10, true,
			"churn 逐周期抬升碎片度，带内不空转、越线才整理"),
		makeGate("long-max-degree-bounded", "长期运行中碎片度不失控", "max ≤ 0.15",
			fmt.Sprintf("max=%.4f", lr.MaxDegree), lr.MaxDegree <= 0.15, true,
			"题面故障后曾升到 0.12；修复策略下峰值由触发线附近控制"),
		makeGate("long-peak-rss-le-400mb", "长稳进程峰值内存 ≤ 400MB", "≤ 400 MB",
			fmt.Sprintf("peak=%.1f MB", float64(peakRSS)/(1<<20)), peakRSS > 0 && peakRSS <= 400<<20, true,
			fmt.Sprintf("采样 %d 个；末堆 %.1fMB", len(samples), float64(finalMem.HeapAllocBytes)/(1<<20))),
		makeGate("long-rss-no-drift", "RSS 无单调漂移", "后/前中位数 ≤ 1.30",
			fmt.Sprintf("ratio=%.3f", drift), drift == 0 || drift <= 1.30, true,
			"元数据规模恒定（段数随 churn 有界增减），搬运缓冲有界复用"),
		makeGate("long-goroutine-stable", "goroutine 不泄漏", "末-初 ≤ +4",
			fmt.Sprintf("initial=%d final=%d delta=%d", initialMem.NumGoroutine, finalMem.NumGoroutine, goroutineDelta),
			goroutineDelta <= 4, true, "引擎整理同步执行，不残留后台 goroutine"),
	}

	printGates(r)
	if err := writeReport(jsonPath, r); err != nil {
		fmt.Fprintf(os.Stderr, "写报告失败: %v\n", err)
		return 2
	}
	fmt.Printf("报告已写入 %s\n", jsonPath)
	for _, g := range r.Gates {
		if g.Hard && !g.Pass {
			fmt.Printf("long 硬门未通过: %s (%s)\n", g.ID, g.Measured)
			return 1
		}
	}
	fmt.Println("long 边界长稳全部硬门通过")
	return 0
}

func rssMedian(xs []rssSample) int64 {
	v := make([]int64, len(xs))
	for i, s := range xs {
		v[i] = s.RSSBytes
	}
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	return v[len(v)/2]
}
