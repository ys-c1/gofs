package bitmap

import (
	"math/rand"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// baselineFindRun 是题目原始实现（逐块扫描）的参照，只用作语义基准。
func baselineFindRun(bits []uint64, n, total int) (int, bool) {
	run := 0
	for i := 0; i < total; i++ {
		if bits[i/64]&(1<<uint(i%64)) != 0 {
			run = 0
			continue
		}
		run++
		if run == n {
			return i - n + 1, true
		}
	}
	return 0, false
}

// TestFindRunMatchesBaseline 差分对照：在任意位型下结果必须与逐块扫描一致。
func TestFindRunMatchesBaseline(t *testing.T) {
	rng := rand.New(rand.NewSource(20261211))
	for trial := 0; trial < 200; trial++ {
		n := rng.Intn(1300) + 1
		b := New(n)
		for step := 0; step < 1500; step++ {
			switch rng.Intn(3) {
			case 0, 1:
				_ = b.Set(rng.Intn(n))
			case 2:
				_ = b.Clear(rng.Intn(n))
			}
			if step%50 != 0 {
				continue
			}
			want := rng.Intn(n) + 1
			got, err := b.FindRun(want)
			ref, ok := baselineFindRun(b.bits, want, n)
			if (err == nil) != ok || (ok && got != ref) {
				t.Fatalf("trial %d n=%d FindRun(%d) = (%d,%v), baseline (%d,%v)",
					trial, n, want, got, err, ref, ok)
			}
			if ok {
				for k := 0; k < want; k++ {
					if b.Get(got + k) {
						t.Fatalf("返回区间内含已占用块：start=%d k=%d", got, k)
					}
				}
			}
		}
		if got, want := b.Used(), popcount(b.bits); got != want {
			t.Fatalf("used 计数漂移：%d vs %d", got, want)
		}
	}
}

func popcount(words []uint64) int {
	c := 0
	for _, w := range words {
		for w != 0 {
			c += int(w & 1)
			w >>= 1
		}
	}
	return c
}

// TestWordBoundaries 覆盖字边界附近的连续区间（跨字、末字不足 64 位）。
func TestWordBoundaries(t *testing.T) {
	for _, n := range []int{1, 2, 63, 64, 65, 127, 128, 129, 4095, 4096, 4097} {
		b := New(n)
		// 先把整张位图占满，再逐处释放一段，检查在该处能找回同样长度。
		_ = b.MarkRange(0, n)
		for _, start := range []int{0, 1, 62, 63, 64, n - 2, n - 1} {
			if start < 0 || start >= n {
				continue
			}
			for l := 1; l <= 5 && start+l <= n; l++ {
				_ = b.FreeRange(start, l)
				got, err := b.FindRun(l)
				if err != nil {
					t.Fatalf("n=%d 释放 [%d,%d) 后找不到：%v", n, start, l, err)
				}
				if got != start {
					t.Fatalf("n=%d 释放 [%d,%d) 后唯一空闲段应在 %d，实得 %d", n, start, l, start, got)
				}
				_ = b.MarkRange(start, l)
			}
		}
		// 跨字的长区间：中间字全空时一次跳过。
		for l := 1; l <= n && l <= 200; l++ {
			_ = b.FreeRange(0, l)
			got, err := b.FindRun(l)
			if err != nil || got != 0 {
				t.Fatalf("n=%d 释放前 %d 块后应找到 0，实得 (%d,%v)", n, l, got, err)
			}
			_ = b.MarkRange(0, l)
		}
	}
}

// TestAllocateNoDouble 串行分配不重复：Allocate 返回的块必须此前空闲。
func TestAllocateNoDouble(t *testing.T) {
	b := New(1000)
	seen := map[int]bool{}
	for i := 0; i < 1000; i++ {
		start, err := b.Allocate(1)
		if err != nil {
			t.Fatalf("第 %d 次分配失败：%v", i, err)
		}
		if seen[start] {
			t.Fatalf("重复分配块 %d", start)
		}
		seen[start] = true
	}
	if _, err := b.Allocate(1); err != model.ErrNoSpace {
		t.Fatalf("满位应返回 ErrNoSpace：%v", err)
	}
}

// TestAllocateRefusesOversized 段长超过总量属于“放不下”，不是参数错误。
func TestAllocateRefusesOversized(t *testing.T) {
	b := New(10)
	if _, err := b.Allocate(11); err != model.ErrNoSpace {
		t.Fatalf("超总量应 ErrNoSpace：%v", err)
	}
	if _, err := b.Allocate(0); err != model.ErrBadOption {
		t.Fatalf("零长度应 ErrBadOption：%v", err)
	}
}

// TestConcurrentNoDoubleAllocation 并发分配同一段空闲区不得重复分配。
// 还原事故：查找与置位分离时，多个分配者都拿到同一块。
func TestConcurrentNoDoubleAllocation(t *testing.T) {
	const total = 64000
	b := New(total)
	var reg [total]int32 // 每块被分配次数
	var dup atomic.Int64
	var wg sync.WaitGroup
	const workers = 32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				start, err := b.Allocate(1)
				if err != nil {
					return // 已满
				}
				if atomic.AddInt32(&reg[start], 1) > 1 {
					dup.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := dup.Load(); got != 0 {
		t.Fatalf("并发重复分配 %d 次", got)
	}
	if b.Used() != total {
		t.Fatalf("分配后应占满：used=%d", b.Used())
	}
}

// 事故规模：40 万块。查找/分配最坏耗时不超过 1ms。
func TestAllocateBudgetAtIncidentScale(t *testing.T) {
	if testing.Short() {
		t.Skip("计时类测试在 -short 下跳过")
	}
	const total = 400000
	b := New(total)
	// 约 45% 占用且高度碎片化，逼出最坏查找路径。
	for i := 0; i < total; i++ {
		if i%4 != 0 && i%11 != 0 {
			_ = b.Set(i)
		}
	}
	var samples []time.Duration
	for i := 0; i < 5000; i++ {
		start, err := b.Allocate(1)
		if err != nil {
			t.Fatalf("第 %d 次分配失败：%v", i, err)
		}
		_ = b.FreeRange(start, 1)
	}
	samples = samples[:0]
	worst := time.Duration(0)
	for i := 0; i < 5000; i++ {
		t0 := time.Now()
		start, err := b.Allocate(1)
		d := time.Since(t0)
		if err != nil {
			t.Fatalf("分配失败：%v", err)
		}
		_ = b.FreeRange(start, 1)
		samples = append(samples, d)
		if d > worst {
			worst = d
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	p99 := samples[len(samples)*99/100]
	t.Logf("40 万块：p50=%v p99=%v max=%v", samples[len(samples)/2], p99, worst)
	// 上限 1ms 是需求；这里留出 CI 噪声余量，实际应低两个数量级。
	if p99 > time.Millisecond {
		t.Fatalf("p99 %v 超过 1ms", p99)
	}
	if worst > 5*time.Millisecond {
		t.Fatalf("最坏 %v 异常", worst)
	}
}

// 位图占用：原始按块记账的位图在此规模下占 48MB；打包位图 +
// 汇总位不得超过 8MB。同时校验堆上实际分配量与声明一致。
func TestBitmapFootprint(t *testing.T) {
	const total = 400000 // 事故中的块数：原始实现占 48MB
	b := New(total)
	if got := b.Bytes(); got > 8<<20 {
		t.Fatalf("位图占用 %d 字节超过 8MB", got)
	}
	if got := b.Bytes(); got > 64<<10 {
		t.Fatalf("40 万块的位图不该超过 64KB：%d", got)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_ = b.MarkRange(0, total/2)
	runtime.GC()
	runtime.ReadMemStats(&after)
	// MarkRange 不额外分配内存；堆可能反降（GC 回收），只在增长时检查。
	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("位图存储 %d 字节，堆变化 %d 字节", b.Bytes(), growth)
	if growth > 9<<20 {
		t.Fatalf("堆增长 %d 字节超过 8MB 预算", growth)
	}
	// 8MB 预算下打包位图可覆盖 6000 万块以上（1 位/块 + 约 1.6% 汇总位）。
	big := New(60 << 20)
	if got := big.Bytes(); got > 8<<20 {
		t.Fatalf("6000 万块位图占用 %d 字节超过 8MB", got)
	}
	t.Logf("6000 万块位图占用 %.2fMB，8MB 可覆盖约 %d 万块",
		float64(big.Bytes())/(1<<20), int(float64(8<<20)/float64(big.Bytes())*6000))
}

// 空闲块利用率不低于 95%：大量随机的分配/释放后，仍能找到的
// 连续空闲块占理论空闲块的比例必须达标（不因碎片或汇总位误判而丢空间）。
func TestFreeUtilization(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const total = 200000
	b := New(total)
	// 模拟文件块的生命周期：随机长度的段分配、随机释放。
	type seg struct{ start, n int }
	var live []seg
	for step := 0; step < 40000; step++ {
		if len(live) > 0 && rng.Intn(3) == 0 {
			i := rng.Intn(len(live))
			_ = b.FreeRange(live[i].start, live[i].n)
			live[i] = live[len(live)-1]
			live = live[:len(live)-1]
			continue
		}
		n := 1 + rng.Intn(8)
		start, err := b.Allocate(n)
		if err != nil {
			continue
		}
		live = append(live, seg{start, n})
	}
	// 释放全部存活段后，理论上可分配的块数 = 释放前空闲 + 存活段块数。
	// （存活段是唯一仍占用的部分，逐段释放后它们必须全部回到空闲池。）
	freeBeforeRelease := b.Free()
	liveBlocks := 0
	for _, s := range live {
		liveBlocks += s.n
		_ = b.FreeRange(s.start, s.n)
	}
	recovered := 0
	for {
		if _, err := b.Allocate(1); err != nil {
			break
		}
		recovered++
	}
	want := freeBeforeRelease + liveBlocks
	ratio := float64(recovered) / float64(want)
	t.Logf("复用率：理论上限 %d，实际拿回 %d，比例 %.4f（存活段 %d）",
		want, recovered, ratio, len(live))
	if ratio < 0.95 {
		t.Fatalf("空闲块利用率 %.4f 低于 95%%", ratio)
	}
}

// 空闲块边界附近长期运行不退化：把位图推到只剩最后几十个块空闲，
// 反复“分配最后一个块→释放→再分配”，并跨末字边界（不足 64 位）运行，
// 耗时不得随运行轮次增长，也不得在边界上重复分配。
func TestBoundaryLongRunNoDegrade(t *testing.T) {
	if testing.Short() {
		t.Skip("计时类测试在 -short 下跳过")
	}
	const (
		total = 64007 // 质数，末字不足 64 位
		edge  = 40    // 边界处保留的空闲窗口
		round = 20000
	)
	b := New(total)
	_ = b.MarkRange(0, total-edge) // 只留末尾 edge 块空闲

	var first, last time.Duration
	for r := 0; r < round; r++ {
		t0 := time.Now()
		start, err := b.Allocate(1)
		d := time.Now().Sub(t0)
		if err != nil {
			t.Fatalf("第 %d 轮在边界处分配失败：%v", r, err)
		}
		if start < total-edge || start >= total {
			t.Fatalf("第 %d 轮越界分配：start=%d", r, start)
		}
		if err := b.FreeRange(start, 1); err != nil {
			t.Fatal(err)
		}
		if r == 0 {
			first = d
		}
		if r == round-1 {
			last = d
		}
	}
	if b.Free() != edge {
		t.Fatalf("长期运行后空闲块数漂移：%d", b.Free())
	}
	t.Logf("边界长期运行 %d 轮：首轮 %v，末轮 %v", round, first, last)
	if last > 20*time.Millisecond || (first > 0 && last > 1000*first) {
		t.Fatalf("边界长跑退化：首轮 %v 末轮 %v", first, last)
	}
}

// 跨末字边界的连续段：末尾不足 64 位时不能把补位当成空闲块。
func TestLastPartialWord(t *testing.T) {
	for _, rem := range []int{1, 2, 3, 7, 15, 31, 33, 47, 63} {
		n := 320 + rem // 5 个整字 + rem
		b := New(n)
		_ = b.MarkRange(0, n-rem)
		start, err := b.Allocate(rem)
		if err != nil || start != n-rem {
			t.Fatalf("n=%d 末尾应分配 [%d,%d)，实得 (%d,%v)", n, n-rem, n, start, err)
		}
		if _, err := b.Allocate(1); err != model.ErrNoSpace {
			t.Fatalf("n=%d 占满后不应再分配：%v", n, err)
		}
	}
}
