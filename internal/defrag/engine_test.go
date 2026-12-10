package defrag

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

// countingMover 统计 Relocate 调用次数，用于证明单飞：
// 8 个并发 Compact 只能触发一轮搬迁。
type countingMover struct {
	calls atomic.Int64
	inner Mover
}

func (m *countingMover) Relocate(ctx context.Context, seg *Segment, src, dst Extent, q int64, yield func() error) (int64, uint32, error) {
	m.calls.Add(1)
	return m.inner.Relocate(ctx, seg, src, dst, q, yield)
}

func TestCompactSingleFlight(t *testing.T) {
	st := BuildStory(DefaultStoryConfig())
	dir := NewDirectory()
	for _, s := range st.Segments {
		_ = dir.Add(s)
	}
	alloc := NewAllocator(st.DeviceTotal, st.Extents)
	cm := &countingMover{inner: &ModelMover{}}
	eng := NewEngine(dir, alloc, Config{
		UnitBytes: st.Config.UnitBytes, StartDegree: 0.08, StopDegree: 0.045,
		BudgetBytes: 20 << 30, PackUnits: 512, QuantumBytes: 1 << 20, Mover: cm,
	})

	const n = 8
	var wg sync.WaitGroup
	reports := make([]*Report, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			reports[i], errs[i] = eng.Compact(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发 Compact[%d] 错误: %v", i, err)
		}
		if reports[i] == nil {
			t.Fatalf("并发 Compact[%d] 无报告", i)
		}
	}
	rid := reports[0].RunID
	for i, r := range reports {
		if r.RunID != rid {
			t.Fatalf("调用 %d 得到 RunID=%d，应共享同一次运行 %d", i, r.RunID, rid)
		}
		if r.MovedBytes != reports[0].MovedBytes || r.Moves != reports[0].Moves {
			t.Fatalf("并发调用拿到不同结果: %+v vs %+v", r, reports[0])
		}
	}
	if got := cm.calls.Load(); got != int64(reports[0].Moves) {
		t.Fatalf("Mover 调用 %d 次，但报告搬迁段数 %d——并发整理没有单飞", got, reports[0].Moves)
	}
	if reports[0].DegreeAfter >= 0.05 {
		t.Fatalf("单飞整理后碎片度 %.5f 未达标", reports[0].DegreeAfter)
	}
}

func TestCompactContextCancel(t *testing.T) {
	st := BuildStory(DefaultStoryConfig())
	eng, _, _ := st.NewStoryEngine()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.Compact(ctx); err == nil {
		t.Fatal("已取消的上下文应让 Compact 返回错误")
	}
	// 取消的是一次独立运行；之后新的 Background 运行应正常（单飞状态已清理）。
	rep, err := eng.Compact(context.Background())
	if err != nil {
		t.Fatalf("取消后再次整理失败: %v", err)
	}
	if rep.DegreeAfter >= 0.05 {
		t.Fatalf("恢复运行后碎片度 %.5f 未达标", rep.DegreeAfter)
	}
}
