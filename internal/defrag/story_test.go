package defrag

import (
	"context"
	"math"
	"testing"
)

// 题面校准：初始碎片度 0.08；故障策略搬 1200 段后 0.12；
// 修复引擎降到 0.05 以下且搬迁不超过 20GB。
func TestStoryCalibration(t *testing.T) {
	st := BuildStory(DefaultStoryConfig())
	if len(st.Segments) != 1600 || len(st.Extents) != 1600 {
		t.Fatalf("场景段数=%d", len(st.Segments))
	}
	f0 := Fragmentation(CoalesceExtents(st.Extents))
	if math.Abs(f0-0.08) > 1e-9 {
		t.Fatalf("初始碎片度=%.6f，应恰为 0.08", f0)
	}
	var totalLen int64
	for _, e := range st.Extents {
		totalLen += e.Len
	}
	if totalLen != 20000 {
		t.Fatalf("布局总长=%d， want 20000", totalLen)
	}
	if st.TotalLive != 16800 {
		t.Fatalf("有效单位=%d， want 16800", st.TotalLive)
	}

	after, appended := NaiveRelocatePathology(st.Extents, 1200)
	if appended != 3333 {
		t.Fatalf("故障策略追加长度=%d， want 3333", appended)
	}
	fNaive := Fragmentation(CoalesceExtents(after))
	if fNaive < 0.118 || fNaive > 0.122 {
		t.Fatalf("naive 后碎片度=%.5f，应复现题面 0.12", fNaive)
	}
	if fNaive <= f0 {
		t.Fatal("故障策略应使碎片度上升")
	}
}

func TestGoodEngineMeetsStorySLO(t *testing.T) {
	st := BuildStory(DefaultStoryConfig())
	eng, _, _ := st.NewStoryEngine()
	rep, err := eng.Compact(context.Background())
	if err != nil {
		t.Fatalf("整理失败: %v", err)
	}
	if rep.DegreeBefore != 0.08 {
		t.Fatalf("before=%.4f want 0.08", rep.DegreeBefore)
	}
	if rep.DegreeAfter >= 0.05 {
		t.Fatalf("整理后碎片度=%.5f，必须 < 0.05", rep.DegreeAfter)
	}
	if rep.DegreeAfter > rep.DegreeBefore {
		t.Fatal("整理后碎片度不应升高")
	}
	if rep.MovedBytes > 20<<30 {
		t.Fatalf("搬迁 %d 字节超过 20GB", rep.MovedBytes)
	}
	if rep.MovedBytes <= 0 || rep.Moves <= 0 || rep.Batches <= 0 {
		t.Fatalf("应有实际搬迁: moves=%d batches=%d bytes=%d", rep.Moves, rep.Batches, rep.MovedBytes)
	}
	if rep.StopReason != "degree-target" {
		t.Fatalf("停止原因=%s， want degree-target", rep.StopReason)
	}
	// 所有段仍可解析，且数量不变（搬迁不删段）。
	if eng.Directory().Count() != 1600 {
		t.Fatalf("段数=%d，搬迁不应删除段", eng.Directory().Count())
	}
}

func TestEngineBudgetIsHard(t *testing.T) {
	// 预算只有 3000 个单位（3GiB）且把停止线压到极低：
	// 引擎必须在预算内停止，MovedBytes 永不超过预算。
	st := BuildStory(DefaultStoryConfig())
	dir := NewDirectory()
	for _, s := range st.Segments {
		_ = dir.Add(s)
	}
	alloc := NewAllocator(st.DeviceTotal, st.Extents)
	budget := int64(3000) * st.Config.UnitBytes
	eng := NewEngine(dir, alloc, Config{
		UnitBytes: st.Config.UnitBytes, StartDegree: 0.08, StopDegree: 0.01,
		BudgetBytes: budget, PackUnits: 512, QuantumBytes: 1 << 20, Mover: &ModelMover{},
	})
	rep, err := eng.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.MovedBytes > budget {
		t.Fatalf("搬迁 %d 超过预算 %d（超出 %d）", rep.MovedBytes, budget, rep.MovedBytes-budget)
	}
	if rep.StopReason != "budget" && rep.DegreeAfter <= 0.01 {
		t.Fatalf("极低停止线下应因预算停止， reason=%s degree=%.5f", rep.StopReason, rep.DegreeAfter)
	}
}

func TestHysteresisBand(t *testing.T) {
	h := DefaultHysteresis()
	cases := []struct {
		deg  float64
		want Action
	}{
		{0.0, ActionSkip},
		{0.0449, ActionSkip},
		{0.045, ActionSkip}, // 停止线以下：一轮已达标，不重复触发
		{0.06, ActionSkip},  // 滞回带内
		{0.0799, ActionSkip},
		{0.08, ActionRun}, // 启动线
		{0.12, ActionRun},
	}
	for _, c := range cases {
		if got := h.Evaluate(c.deg); got != c.want {
			t.Fatalf("degree=%.4f action=%d want %d", c.deg, got, c.want)
		}
	}
}

func TestBoundaryLoopNoThrash(t *testing.T) {
	st := BuildStory(DefaultStoryConfig())
	eng, _, _ := st.NewStoryEngine()
	churn := NewChurner(eng, 120, 24)
	before := ReadMemStats().NumGoroutine
	lr, err := eng.RunBoundaryLoop(context.Background(), 24, churn.Cycle, DefaultHysteresis())
	if err != nil {
		t.Fatalf("边界循环出错: %v", err)
	}
	if lr.Cycles != 24 {
		t.Fatalf("周期数=%d", lr.Cycles)
	}
	if lr.Runs == 0 || lr.Skips == 0 {
		t.Fatalf("应同时出现 run 与 band-skip： runs=%d skips=%d", lr.Runs, lr.Skips)
	}
	var runsConverged int
	for _, c := range lr.CyclesLog {
		if c.Action == "run" {
			runsConverged++
			if c.StopReason == "no-space" {
				t.Fatalf("cycle %d 出现 no-space，边界运行不可靠", c.Cycle)
			}
			if c.DegreeAfter >= DefaultHysteresis().StopDegree+1e-9 && c.StopReason == "degree-target" {
				t.Fatalf("cycle %d 整理后碎片度 %.5f 未达停止线", c.Cycle, c.DegreeAfter)
			}
		}
	}
	if runsConverged != lr.Runs {
		t.Fatalf("run 计数不一致")
	}
	after := ReadMemStats().NumGoroutine
	if after > before+4 {
		t.Fatalf("goroutine 泄漏： before=%d after=%d", before, after)
	}
}
