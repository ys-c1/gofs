package sparsemap

import (
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// 构造 1000 个逻辑块、600 个空洞的文件：映射 400 个偶数块（0、2…798），
// 物理块全部不连续，保证每块独立成区间（最坏碎片形态）。
func newSparse1000(t *testing.T) *Map {
	t.Helper()
	x := New()
	for l := 0; l < 800; l += 2 {
		if err := x.Set(l, 10000+l*3); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func TestUsedMatchesReality(t *testing.T) {
	x := newSparse1000(t)

	// 占用必须按真实映射统计：400 块，而不是逻辑大小 1000。
	if got := x.UsedBlocks(); got != 400 {
		t.Fatalf("占用虚高：统计 %d，真实 400", got)
	}
	// 逐块核对映射与空洞：偶数块 0..798 有映射（400 个），其余 600 个为空洞。
	holes := 0
	for l := 0; l < 1000; l++ {
		_, mapped := x.Get(l)
		if l < 800 && l%2 == 0 {
			if !mapped {
				t.Fatalf("块 %d 应有映射", l)
			}
		} else if mapped {
			t.Fatalf("块 %d 应为空洞", l)
		} else {
			holes++
		}
	}
	if holes != 600 {
		t.Fatalf("空洞数应为 600：%d", holes)
	}
	if r := x.HoleRatio(1000); r < 0.599 || r > 0.601 {
		t.Fatalf("空洞比例应在 0.6 边界：%v", r)
	}

	// 打洞后占用同步下降；写回后占用同步回升，始终与真实一致。
	if err := x.Punch(0, 10); err != nil { // 删掉 5 个偶数块
		t.Fatal(err)
	}
	if got := x.UsedBlocks(); got != 395 {
		t.Fatalf("打洞后占用应为 395：%d", got)
	}
	if n := x.Holes(0, 1000); n != 605 {
		t.Fatalf("打洞后空洞应为 605：%d", n)
	}
	for l := 0; l < 10; l += 2 {
		if err := x.Set(l, 20000+l); err != nil {
			t.Fatal(err)
		}
	}
	if got := x.UsedBlocks(); got != 400 {
		t.Fatalf("写回后占用应恢复 400：%d", got)
	}
}

func TestExtentMergeAndSplit(t *testing.T) {
	x := New()
	// 逻辑相邻且物理连续 -> 合并成一个区间。
	for l := 0; l < 10; l++ {
		if err := x.Set(l, 500+l); err != nil {
			t.Fatal(err)
		}
	}
	if x.ExtentCount() != 1 || x.UsedBlocks() != 10 {
		t.Fatalf("应合并为 1 个区间：%d 个，占用 %d", x.ExtentCount(), x.UsedBlocks())
	}
	// 物理不连续的相邻写入 -> 不合并。
	if err := x.Set(10, 999); err != nil {
		t.Fatal(err)
	}
	if x.ExtentCount() != 2 {
		t.Fatalf("物理不连续不应合并：%d 个区间", x.ExtentCount())
	}
	// 区间中部打洞 -> 一分为二，映射其余部分不变。
	if err := x.Punch(5, 1); err != nil {
		t.Fatal(err)
	}
	if x.ExtentCount() != 3 || x.UsedBlocks() != 10 {
		t.Fatalf("打洞后应为 3 个区间、占用 10：%d %d", x.ExtentCount(), x.UsedBlocks())
	}
	if p, ok := x.Get(4); !ok || p != 504 {
		t.Fatalf("洞左侧映射被破坏：%d %v", p, ok)
	}
	if p, ok := x.Get(6); !ok || p != 506 {
		t.Fatalf("洞右侧映射被破坏：%d %v", p, ok)
	}
	if x.IsHole(5) != true {
		t.Fatal("块 5 应为空洞")
	}
	// Punch 后残余段的物理地址必须原样保持，不能平移。
	if p, ok := x.Get(7); !ok || p != 507 {
		t.Fatalf("打洞后右侧物理地址被篡改：%d %v", p, ok)
	}
	// 用物理连续的块填洞 -> 重新合并回单区间。
	if err := x.Set(5, 505); err != nil {
		t.Fatal(err)
	}
	if x.ExtentCount() != 2 || x.UsedBlocks() != 11 {
		t.Fatalf("填洞后应合并：%d 个区间，占用 %d", x.ExtentCount(), x.UsedBlocks())
	}
	// 覆盖单块映射（物理块改址）只影响该块。
	if err := x.Set(3, 777); err != nil {
		t.Fatal(err)
	}
	if p, ok := x.Get(3); !ok || p != 777 {
		t.Fatalf("覆盖映射失败：%d %v", p, ok)
	}
	if p, ok := x.Get(2); !ok || p != 502 {
		t.Fatalf("覆盖波及左邻：%d %v", p, ok)
	}
	if p, ok := x.Get(4); !ok || p != 504 {
		t.Fatalf("覆盖波及右邻：%d %v", p, ok)
	}
	if x.UsedBlocks() != 11 {
		t.Fatalf("覆盖不应改变占用：%d", x.UsedBlocks())
	}
}

func TestHolesRanges(t *testing.T) {
	x := newSparse1000(t)
	cases := []struct {
		from, to, want int
	}{
		{0, 1000, 600},
		{0, 10, 5},    // 前 10 块：5 偶 5 奇
		{1, 10, 5},    // 奇数起点
		{0, 1, 0},     // 单块已映射
		{1, 2, 1},     // 单块空洞
		{100, 100, 0}, // 空区间
		{801, 802, 1}, // 未映射区里的空洞
		{900, 901, 1},
	}
	for _, c := range cases {
		if got := x.Holes(c.from, c.to); got != c.want {
			t.Fatalf("Holes(%d,%d)=%d，要 %d", c.from, c.to, got, c.want)
		}
	}
	// 跨整块打洞后再核对边界。
	if err := x.Punch(100, 200); err != nil {
		t.Fatal(err)
	}
	if x.Holes(0, 1000) != 1000-x.UsedBlocks() {
		t.Fatal("空洞数与占用不再互补")
	}
	if err := x.Punch(0, 0); err != nil {
		t.Fatal(err)
	}
	if err := x.Set(-1, 0); err != model.ErrBadOption {
		t.Fatal("非法逻辑块应报错")
	}
	if err := x.Set(0, -2); err != model.ErrBadOption {
		t.Fatal("非法物理块应报错")
	}
	if err := x.Punch(-1, 1); err != model.ErrBadOption {
		t.Fatal("非法打洞区间应报错")
	}
}

func TestSetMinusOnePunches(t *testing.T) {
	x := New()
	_ = x.Set(7, 42)
	if err := x.Set(7, -1); err != nil {
		t.Fatal(err)
	}
	if _, ok := x.Get(7); ok {
		t.Fatal("物理块 -1 应当作打洞")
	}
	if x.UsedBlocks() != 0 || x.ExtentCount() != 0 {
		t.Fatal("打洞后应为空映射")
	}
}

// BenchmarkHoles 验证空洞查询不逐块扫描：1000 块规模须远低于 1ms。
func BenchmarkHoles(b *testing.B) {
	x := newSparse1000(&testing.T{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n := x.Holes(0, 1000); n != 600 {
			b.Fatalf("空洞数错误：%d", n)
		}
	}
}

func TestHolesUnder1ms(t *testing.T) {
	x := newSparse1000(t)
	// 预热后计时，单次查询必须低于 1ms。
	_ = x.Holes(0, 1000)
	start := time.Now()
	const rounds = 1000
	for i := 0; i < rounds; i++ {
		if n := x.Holes(0, 1000); n != 600 {
			t.Fatalf("空洞数错误：%d", n)
		}
	}
	avg := time.Since(start).Nanoseconds() / rounds
	if avg >= 1_000_000 {
		t.Fatalf("平均查询 %d ns，超过 1ms 预算", avg)
	}
	t.Logf("空洞查询平均耗时：%d ns/次", avg)
}

// bulkLoad 仅供测试：按有序、互不重叠的区间直接建表，绕过逐条 Set 的 O(n²) 搬移；
// 预分配精确容量，避免切片反复扩容产生的峰值内存。
func bulkLoad(ext []Extent) *Map {
	x := New()
	x.exts = make([]Extent, 0, len(ext))
	used := 0
	for _, e := range ext {
		if len(x.exts) > 0 {
			prev := x.exts[len(x.exts)-1]
			if prev.lend() > e.LStart {
				panic("bulkLoad 要求区间有序且不重叠")
			}
		}
		x.exts = append(x.exts, e)
		used += e.Len
	}
	x.used = used
	return x
}

// TestMemoryUnder64MB：最坏情况——每个已映射块各自成区间，
// 100 万块（区间）的元数据仍须低于 64MB（每区间 24 字节，含切片扩容余量上界约 32MB）。
func TestMemoryUnder64MB(t *testing.T) {
	const blocks = 1_000_000
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	ext := make([]Extent, blocks)
	for k := 0; k < blocks; k++ {
		ext[k] = Extent{LStart: k * 2, PStart: k*7 + 3, Len: 1} // 逻辑相邻、物理不连续
	}
	x := bulkLoad(ext)
	if x.ExtentCount() != blocks || x.UsedBlocks() != blocks {
		t.Fatalf("区间/占用不对：%d %d", x.ExtentCount(), x.UsedBlocks())
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	grown := after.HeapAlloc - before.HeapAlloc
	const limit = 64 * 1024 * 1024
	t.Logf("映射 %d 个独立区间，堆增长 %d 字节（%.2f MB），上限 64MB",
		blocks, grown, float64(grown)/1024/1024)
	if grown >= limit {
		t.Fatalf("内存 %d 字节超过 64MB", grown)
	}

	// 随机核对，防止大表下二分查找出错。
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 1000; i++ {
		k := rng.Intn(blocks)
		l := k * 2
		p, ok := x.Get(l)
		if !ok || p != k*7+3 {
			t.Fatalf("块 %d 映射错误：%d %v", l, p, ok)
		}
		if x.IsHole(l+1) != true {
			t.Fatalf("块 %d 应为空洞", l+1)
		}
	}
}

// TestFragmentedViaAPI 用真实 API 验证最坏碎片形态：物理不连续的相邻写入不会被合并。
func TestFragmentedViaAPI(t *testing.T) {
	const blocks = 20_000
	x := New()
	for k := 0; k < blocks; k++ {
		if err := x.Set(k, k*13+1); err != nil { // 物理块全部不连续
			t.Fatal(err)
		}
	}
	if x.ExtentCount() != blocks || x.UsedBlocks() != blocks {
		t.Fatalf("应块块成区间：区间 %d 占用 %d", x.ExtentCount(), x.UsedBlocks())
	}
	if h := x.Holes(blocks, blocks*2); h != blocks {
		t.Fatalf("后半段应全为空洞：%d", h)
	}
}

// TestConcurrentWrites 并发写入下映射必须一致、不丢块、统计不漂移。
func TestConcurrentWrites(t *testing.T) {
	x := New()
	const workers = 8
	const perWorker = 5000
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(off int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(off) + 1))
			for i := 0; i < perWorker; i++ {
				l := rng.Intn(1000)
				if rng.Intn(5) == 0 {
					_ = x.Punch(l, 1)
				} else {
					_ = x.Set(l, 9000+l) // 物理块只由逻辑块决定，并发写同块结果收敛
				}
			}
		}(w)
	}
	wg.Wait()

	// 不变量 1：每个逻辑块的状态在 Get 与区间快照里必须一致。
	snap := x.Extents()
	mapped := 0
	for _, e := range snap {
		if e.Len <= 0 {
			t.Fatal("出现非正长度区间")
		}
		mapped += e.Len
		for d := 0; d < e.Len; d++ {
			p, ok := x.Get(e.LStart + d)
			if !ok || p != e.PStart+d {
				t.Fatalf("快照与实时映射不一致：逻辑块 %d", e.LStart+d)
			}
		}
	}
	if mapped != x.UsedBlocks() {
		t.Fatalf("占用统计漂移：区间合计 %d，计数器 %d", mapped, x.UsedBlocks())
	}
	// 不变量 2：区间有序、互不重叠。
	for i := 1; i < len(snap); i++ {
		if snap[i-1].lend() >= snap[i].LStart {
			t.Fatalf("区间重叠或失序：%v %v", snap[i-1], snap[i])
		}
	}
	// 不变量 3：空洞数与占用互补。
	if h := x.Holes(0, 1000); h != 1000-x.UsedBlocks() {
		t.Fatalf("空洞 %d 与占用 %d 不互补", h, x.UsedBlocks())
	}
}

// TestBoundary06LongRun 在空洞比例 0.6 这一边界上反复增删，长期运行不变量不破。
func TestBoundary06LongRun(t *testing.T) {
	const logical = 1000
	const target = 400 // 已映射块数，对应 0.6 空洞
	x := New()
	rng := rand.New(rand.NewSource(42))

	toggle := make([]bool, logical)
	onCount := 0
	bump := func(l int, on bool) {
		if toggle[l] == on {
			return
		}
		toggle[l] = on
		if on {
			if err := x.Set(l, 30000+l); err != nil {
				t.Fatal(err)
			}
			onCount++
		} else if err := x.Punch(l, 1); err != nil {
			t.Fatal(err)
		} else {
			onCount--
		}
	}

	// 初始化到精确 0.6。
	for l := 0; l < target; l++ {
		bump(l, true)
	}

	const iterations = 100_000
	for it := 0; it < iterations; it++ {
		// 随机翻一块，再把映射数拉回 400，使空洞比例始终贴在 0.6。
		l := rng.Intn(logical)
		bump(l, !toggle[l])
		switch {
		case onCount < target:
			for k, v := range toggle {
				if !v {
					bump(k, true)
					if onCount == target {
						break
					}
				}
			}
		case onCount > target:
			for k, v := range toggle {
				if v {
					bump(k, false)
					if onCount == target {
						break
					}
				}
			}
		}

		// 周期性全量校验，保证长期运行不异常。
		if it%2048 == 0 {
			if onCount != target || x.UsedBlocks() != target {
				t.Fatalf("第 %d 轮占用偏离：model=%d map=%d", it, onCount, x.UsedBlocks())
			}
			if h := x.Holes(0, logical); h != logical-target {
				t.Fatalf("第 %d 轮空洞数偏离：%d", it, h)
			}
			r := x.HoleRatio(logical)
			if r < 0.599 || r > 0.601 {
				t.Fatalf("第 %d 轮空洞比例偏离 0.6：%v", it, r)
			}
			// 逐块交叉验证模型与映射状态。
			for k := 0; k < logical; k++ {
				_, ok := x.Get(k)
				if ok != toggle[k] {
					t.Fatalf("第 %d 轮块 %d 状态不一致：map=%v model=%v", it, k, ok, toggle[k])
				}
			}
		}
	}

	if x.UsedBlocks() != 400 || x.Holes(0, logical) != 600 {
		t.Fatalf("长稳结束状态错误：占用 %d 空洞 %d", x.UsedBlocks(), x.Holes(0, logical))
	}
	t.Logf("长稳 %d 轮通过，最终区间数 %d", iterations, x.ExtentCount())
}
