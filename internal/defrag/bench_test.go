package defrag

import (
	"context"
	"testing"
)

// BenchmarkStoryDegree 测 1600 段场景的碎片度计算（含合并/排序）。
func BenchmarkStoryDegree(b *testing.B) {
	st := BuildStory(DefaultStoryConfig())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Fragmentation(CoalesceExtents(st.Extents))
	}
}

// BenchmarkStoryCompact 测完整一轮好策略整理（记账型搬运器）。
func BenchmarkStoryCompact(b *testing.B) {
	for i := 0; i < b.N; i++ {
		st := BuildStory(DefaultStoryConfig())
		eng, _, _ := st.NewStoryEngine()
		rep, err := eng.Compact(context.Background())
		if err != nil || rep.DegreeAfter >= 0.05 {
			b.Fatalf("compact failed: %v %+v", err, rep)
		}
	}
}

// BenchmarkLatencySmart 测智能策略的延迟排队仿真。
func BenchmarkLatencySmart(b *testing.B) {
	_, _, smart, _ := StoryLatencyConfig(16800 << 20)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := SimulateLatency(smart)
		if r.P99NS <= 0 {
			b.Fatal("empty result")
		}
	}
}
