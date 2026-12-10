package blockfault

import (
	"errors"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// newMirror 建一对写入相同数据的镜像副本。
func newMirror(t *testing.T, blocks, size int, clock Clock) []*Device {
	t.Helper()
	devs := []*Device{NewDevice(blocks, size, clock), NewDevice(blocks, size, clock)}
	for bno := 0; bno < blocks; bno++ {
		buf := make([]byte, size)
		buf[0] = byte('A' + bno)
		if err := devs[0].Write(bno, buf); err != nil {
			t.Fatal(err)
		}
		if err := devs[1].Write(bno, buf); err != nil {
			t.Fatal(err)
		}
	}
	return devs
}

// TestSingleCorruptReadsConsistent：单块损坏时从健康副本读到一致数据。
// 复现“7 个文件不可读”：7 个文件各占一块，主副本对应块全部损坏。
func TestSingleCorruptReadsConsistent(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 7, 16, clock)
	for bno := 0; bno < 7; bno++ {
		devs[0].Inject(bno, Plan{Corrupt: true})
	}
	r := NewReader(devs, 2, clock)

	for bno := 0; bno < 7; bno++ {
		got, err := r.Read(bno)
		if err != nil {
			t.Fatalf("文件 %d 不应不可读：%v", bno, err)
		}
		if got[0] != byte('A'+bno) {
			t.Fatalf("文件 %d 数据不一致：%q", bno, got)
		}
	}
	for bno := 0; bno < 7; bno++ {
		st := r.Stats(bno)
		if st.Failures != 0 {
			t.Fatalf("文件 %d 不应有失败：%d", bno, st.Failures)
		}
	}
}

// TestAllReplicasCorruptReturnsExplicitError：所有副本都坏时明确报错。
func TestAllReplicasCorruptReturnsExplicitError(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 1, 16, clock)
	devs[0].Inject(0, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
	devs[1].Inject(0, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
	r := NewReader(devs, 2, clock)

	if _, err := r.Read(0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("应明确返回 ErrUnavailable：%v", err)
	}
	if st := r.Stats(0); st.Failures != 1 || st.Requests != 1 {
		t.Fatalf("失败统计不对：%+v", st)
	}
}

// TestRetryBounded：重试次数不超过 2 次（单副本最多 3 次尝试）。
func TestRetryBounded(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 1, 16, clock)
	// 主副本持续损坏、健康副本兜底；主副本调用次数应恰为 3。
	devs[0].Inject(0, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
	r := NewReader(devs, 2, clock)

	if _, err := r.Read(0); err != nil {
		t.Fatal(err)
	}
	if got := devs[0].calls[0]; got != 3 {
		t.Fatalf("主副本尝试次数应为 3（首次+2 次重试）：%d", got)
	}
	if got := devs[1].calls[0]; got != 1 {
		t.Fatalf("健康副本应首次即成功：%d", got)
	}

	// retry=0 时只尝试一次，不做任何重试。
	devs[0].calls[0] = 0
	r0 := NewReader(devs[:1], 0, clock)
	if _, err := r0.Read(0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("无重试预算应报错：%v", err)
	}
	if got := devs[0].calls[0]; got != 1 {
		t.Fatalf("无重试预算只应尝试 1 次：%d", got)
	}
}

// TestNonCorruptErrorNotRetried：非损坏错误（块不存在）立即返回，不消耗重试。
func TestNonCorruptErrorNotRetried(t *testing.T) {
	clock := NewVirtualClock()
	dev := NewDevice(2, 16, clock)
	r := NewReader([]*Device{dev}, 2, clock)

	if _, err := r.Read(5); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("应原样返回 ErrNotFound：%v", err)
	}
	if st := r.Stats(5); st.Failures != 1 {
		t.Fatalf("应记一次失败：%+v", st)
	}
}

// TestConsecutiveCorruptBoundary：连续坏块边界上行为不退化——
// 坏块与好块交替，每块结果互不影响，边界两侧各读 500 次均满足预期。
func TestConsecutiveCorruptBoundary(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 4, 16, clock)
	// 块 1、2 的主副本持续损坏（连续坏块），块 0、3 完好。
	for _, bno := range []int{1, 2} {
		devs[0].Inject(bno, Plan{Corrupt: true, Persistent: true})
	}
	r := NewReader(devs, 2, clock)

	for round := 0; round < 500; round++ {
		for bno := 0; bno < 4; bno++ {
			got, err := r.Read(bno)
			if err != nil {
				t.Fatalf("第 %d 轮块 %d 不应失败：%v", round, bno, err)
			}
			if got[0] != byte('A'+bno) {
				t.Fatalf("第 %d 轮块 %d 数据不一致", round, bno)
			}
		}
	}
	for bno := 0; bno < 4; bno++ {
		if st := r.Stats(bno); st.Requests != 500 || st.Failures != 0 {
			t.Fatalf("块 %d 统计不对：%+v", bno, st)
		}
	}
	// 主副本在预算耗尽后不再被多余调用：每块 500 次请求 × 3 次尝试封顶。
	for _, bno := range []int{1, 2} {
		if got := devs[0].calls[bno]; got != 1500 {
			t.Fatalf("块 %d 主副本调用应封顶 1500：%d", bno, got)
		}
	}
}

// TestFailureRateUnderHalfPercent：1000 次读取中仅注入 3 次全副本损坏，
// 失败率 0.3% ≤ 0.5%。
func TestFailureRateUnderHalfPercent(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 8, 16, clock)
	const total = 1000
	// 三个失败点落在不同块（i%8 分别为 4、1、2），避免注入计划互相覆盖。
	failAt := map[int]bool{100: true, 401: true, 802: true}
	for i := range failAt {
		bno := i % 8
		devs[0].Inject(bno, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
		devs[1].Inject(bno, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
	}
	r := NewReader(devs, 2, clock)

	failures := 0
	for i := 0; i < total; i++ {
		if _, err := r.Read(i % 8); err != nil {
			failures++
		}
	}
	if failures != 3 {
		t.Fatalf("失败次数应为 3：%d", failures)
	}
	if rate := float64(failures) / total; rate > 0.005 {
		t.Fatalf("失败率 %.4f 超过 0.5%%", rate)
	}
}

// TestConcurrentRead：并发读取下统计与调用计数仍然正确。
func TestConcurrentRead(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 4, 16, clock)
	devs[0].Inject(1, Plan{Corrupt: true, Persistent: true})
	r := NewReader(devs, 2, clock)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if _, err := r.Read(i % 4); err != nil {
					t.Errorf("并发读失败：%v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	for bno := 0; bno < 4; bno++ {
		if st := r.Stats(bno); st.Requests != 400 || st.Failures != 0 {
			t.Fatalf("块 %d 并发统计不对：%+v", bno, st)
		}
	}
}

// TestP99NormalPath：无故障路径 p99 ≤ 20ms（每次读固定 3ms 虚拟延迟）。
func TestP99NormalPath(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 1, 16, clock)
	devs[0].InjectLatency(0, 3*time.Millisecond)
	r := NewReader(devs, 2, clock)

	for i := 0; i < 1000; i++ {
		if _, err := r.Read(0); err != nil {
			t.Fatal(err)
		}
	}
	if st := r.Stats(0); st.P99 > 20*time.Millisecond {
		t.Fatalf("正常路径 p99 %v 超过 20ms", st.P99)
	}
}

// TestP99RetryPathReproducible：坏块注入后重试路径耗时可复现，且 p99 ≤ 20ms。
// 主副本每次坏块读取 3ms，3 次尝试后切健康副本（3ms），单次请求固定 12ms。
func TestP99RetryPathReproducible(t *testing.T) {
	clock := NewVirtualClock()
	devs := newMirror(t, 1, 16, clock)
	devs[0].InjectLatency(0, 3*time.Millisecond)
	devs[1].InjectLatency(0, 3*time.Millisecond)
	devs[0].Inject(0, Plan{Corrupt: true, Persistent: true})

	measure := func() time.Duration {
		c := NewVirtualClock()
		a := NewDevice(1, 16, c)
		b := NewDevice(1, 16, c)
		buf := make([]byte, 16)
		buf[0] = 'A'
		if err := a.Write(0, buf); err != nil || b.Write(0, buf) != nil {
			t.Fatal("写副本失败")
		}
		a.InjectLatency(0, 3*time.Millisecond)
		b.InjectLatency(0, 3*time.Millisecond)
		a.Inject(0, Plan{Corrupt: true}, Plan{Corrupt: true}, Plan{Corrupt: true})
		rr := NewReader([]*Device{a, b}, 2, c)
		if _, err := rr.Read(0); err != nil {
			t.Fatal(err)
		}
		return rr.Stats(0).P99
	}

	first := measure()
	second := measure()
	if first != second {
		t.Fatalf("重试路径耗时不可复现：%v vs %v", first, second)
	}
	if first != 12*time.Millisecond {
		t.Fatalf("应为 3 次坏读 + 1 次好读 = 12ms：%v", first)
	}
	if first > 20*time.Millisecond {
		t.Fatalf("重试路径 p99 %v 超过 20ms", first)
	}

	// 同一读取器上连续 500 次，p99 同样达标且可复现。
	r := NewReader(devs, 2, clock)
	for i := 0; i < 500; i++ {
		if _, err := r.Read(0); err != nil {
			t.Fatal(err)
		}
	}
	if st := r.Stats(0); st.P99 > 20*time.Millisecond {
		t.Fatalf("重试路径 p99 %v 超过 20ms", st.P99)
	}
}
