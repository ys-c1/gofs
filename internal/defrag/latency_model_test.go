package defrag

import (
	"context"
	"testing"
	"time"
)

// 延迟模型的校准闸门：基线 p99≈4ms；naive 复现 150ms 级恶化；
// smart 读优先小量子策略把 p99 压到 12ms 以下；耗时比 ≤1.5。
func TestLatencyModelCalibration(t *testing.T) {
	scope := int64(16800) << 20
	idleCfg, naiveCfg, smartCfg, baseCfg := StoryLatencyConfig(scope)

	idle := SimulateLatency(idleCfg)
	if idle.Samples != idleCfg.Reads {
		t.Fatalf("idle 样本数=%d want %d", idle.Samples, idleCfg.Reads)
	}
	idleP99 := time.Duration(idle.P99NS)
	if idleP99 < 3*time.Millisecond || idleP99 > 6*time.Millisecond {
		t.Fatalf("基线 p99=%v 偏离题面 4ms 校准带 [3,6]ms", idleP99)
	}

	naive := SimulateLatency(naiveCfg)
	naiveP99 := time.Duration(naive.P99NS)
	if naiveP99 < 80*time.Millisecond {
		t.Fatalf("naive p99=%v 未复现题面 150ms 级恶化", naiveP99)
	}
	if naiveP99 > 250*time.Millisecond {
		t.Fatalf("naive p99=%v 超出预期复现带", naiveP99)
	}

	smart := SimulateLatency(smartCfg)
	smartP99 := time.Duration(smart.P99NS)
	if smartP99 > 12*time.Millisecond {
		t.Fatalf("智能整理 p99=%v 超过硬门 12ms", smartP99)
	}
	if smartP99 >= naiveP99/5 {
		t.Fatalf("smart p99=%v 应远好于 naive=%v", smartP99, naiveP99)
	}

	base := SimulateLatency(baseCfg)
	ratio := DurationRatio(smart, base)
	if ratio > 1.5 {
		t.Fatalf("整理耗时/基线=%.3f 超过 1.5", ratio)
	}
	if ratio < 1.0 {
		t.Fatalf("在线整理耗时不应短于纯搬迁基线: ratio=%.3f", ratio)
	}

	// 确定性：同种子结果必须逐位一致（验收 JSON 可复现）。
	smart2 := SimulateLatency(smartCfg)
	if smart2.P99NS != smart.P99NS || smart2.MigrationMakespanNS != smart.MigrationMakespanNS {
		t.Fatal("延迟模型同种子结果不确定")
	}

	t.Logf("idle p99=%v | naive p99=%v | smart p99=%v (p999=%v) | ratio=%.3f",
		idleP99, naiveP99, smartP99, time.Duration(smart.P999NS), ratio)
}

func TestLatencyModelQuantumSizeMatters(t *testing.T) {
	// 4MiB 大量子在同等策略下尾延迟显著高于 1MiB，证明量子切片是
	// p99 达标的关键机制，而不是闸门被参数放水。
	scope := int64(16800) << 20
	small := SimulateLatency(LatencyConfig{
		Seed: 23, Reads: 12000, ReadRatePerSec: 200, Policy: LatencySmart,
		ReadPriority: true, QuantumBytes: 1 << 20, BandwidthBytesPerSec: 400 << 20,
		QuantumOverheadNS: 200_000, YieldGapNS: 200_000, LiveBytes: scope,
	})
	large := SimulateLatency(LatencyConfig{
		Seed: 23, Reads: 12000, ReadRatePerSec: 200, Policy: LatencySmart,
		ReadPriority: true, QuantumBytes: 4 << 20, BandwidthBytesPerSec: 400 << 20,
		QuantumOverheadNS: 200_000, YieldGapNS: 200_000, LiveBytes: scope,
	})
	if large.P99NS <= small.P99NS {
		t.Fatalf("大量子 p99=%v 应差于小量子 p99=%v", time.Duration(large.P99NS), time.Duration(small.P99NS))
	}
	if time.Duration(small.P99NS) > 12*time.Millisecond {
		t.Fatalf("1MiB 量子 p99=%v 超门", time.Duration(small.P99NS))
	}
}

func TestThrottleAIMD(t *testing.T) {
	th := NewThrottle(ThrottleConfig{
		QuantumBytes: 1 << 20, UnitBytes: 4096,
		Gap: time.Millisecond, MinGap: 0, MaxGap: 10 * time.Millisecond,
		SoftP99: 8 * time.Millisecond, Window: NewLatencyWindow(64),
		Sleeper: func(ctx context.Context, d time.Duration) error { return nil },
	})
	if th.QuantumUnits() != 256 {
		t.Fatalf("量子单位数=%d want 256", th.QuantumUnits())
	}
	// 持续高延迟：间隔按倍增长到上限（退让保护读）。
	for i := 0; i < 40; i++ {
		th.ObserveRead(20 * time.Millisecond)
	}
	if g := th.CurrentGap(); g != 10*time.Millisecond {
		t.Fatalf("高延迟后退让间隔=%v want 上限 10ms", g)
	}

	// 新控制器 + 持续低延迟：间隔减半直到下限（尽快完成整理）。
	low := NewThrottle(ThrottleConfig{
		QuantumBytes: 1 << 20, UnitBytes: 4096,
		Gap: 10 * time.Millisecond, MinGap: 0, MaxGap: 10 * time.Millisecond,
		SoftP99: 8 * time.Millisecond, Window: NewLatencyWindow(64),
		Sleeper: func(ctx context.Context, d time.Duration) error { return nil },
	})
	for i := 0; i < 60; i++ {
		low.ObserveRead(100 * time.Microsecond)
	}
	if g := low.CurrentGap(); g != 0 {
		t.Fatalf("低延迟后间隔应收敛到下限 0， got %v", g)
	}
}
