package rename

import (
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// percentile 返回采样的 q 分位（q∈[0,1]），不修改入参底层数组顺序语义。
func percentile(samples []time.Duration, q float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(float64(len(cp)-1) * q)
	return cp[idx]
}

// assertAccountingInvariant 校验“扁平条目数 == 快照大小 == 各目录直接
// 子项计数之和”，且每个目录的 DirEntryCount 与按父路径统计一致。
func assertAccountingInvariant(t *testing.T, tr *Tree) {
	t.Helper()
	snap := tr.Snapshot()
	if got := tr.Len(); got != len(snap) {
		t.Fatalf("Len()=%d 与 Snapshot 条目数 %d 不一致", got, len(snap))
	}
	direct := map[string]int{}
	for p := range snap {
		if p == rootPath {
			continue
		}
		direct[parentPath(p)]++
	}
	sum := 0
	for dir, want := range direct {
		sum += want
		if got := tr.DirEntryCount(dir); got != want {
			t.Fatalf("DirEntryCount(%q)=%d，期望 %d", dir, got, want)
		}
	}
	if got := tr.DirEntryCount(rootPath); got != direct[rootPath] {
		t.Fatalf("DirEntryCount(/) = %d，期望 %d", got, direct[rootPath])
	}
	if sum != len(snap)-1 {
		t.Fatalf("各目录直接子项之和=%d，非根条目数=%d", sum, len(snap)-1)
	}
}

// TestAcceptNoOverwriteZeroLoss 复现题面“1200 个原文件被静默丢弃”：
// 目标已存在且不覆盖时，必须明确失败，且 1200 次尝试零丢弃、零改动。
func TestAcceptNoOverwriteZeroLoss(t *testing.T) {
	const n = 1200

	t.Run("成对目标全部碰撞", func(t *testing.T) {
		tr := New()
		for i := 0; i < n; i++ {
			if err := tr.Create(fmt.Sprintf("/src/%04d", i), 1000+i); err != nil {
				t.Fatal(err)
			}
			if err := tr.Create(fmt.Sprintf("/dst/%04d", i), 2000+i); err != nil {
				t.Fatal(err)
			}
		}
		before := tr.Snapshot()
		if tr.Len() != 1+2*n {
			t.Fatalf("初始条目数=%d", tr.Len())
		}

		rejected := 0
		for i := 0; i < n; i++ {
			err := tr.Rename(fmt.Sprintf("/src/%04d", i), fmt.Sprintf("/dst/%04d", i), false)
			if err != model.ErrInUse {
				t.Fatalf("第 %d 次碰撞应返回 model.ErrInUse，实际 %v", i, err)
			}
			rejected++
		}
		if rejected != n {
			t.Fatalf("拒绝次数=%d，期望 %d", rejected, n)
		}

		after := tr.Snapshot()
		if !reflect.DeepEqual(before, after) {
			lost, changed := diffMaps(before, after)
			t.Fatalf("被拒改名后目录表发生变化：丢失 %d 条、改动 %d 条", lost, changed)
		}
		for i := 0; i < n; i++ {
			if ino, ok := tr.Lookup(fmt.Sprintf("/src/%04d", i)); !ok || ino != 1000+i {
				t.Fatalf("源 /src/%04d 被破坏：ino=%d ok=%v", i, ino, ok)
			}
			if ino, ok := tr.Lookup(fmt.Sprintf("/dst/%04d", i)); !ok || ino != 2000+i {
				t.Fatalf("目标 /dst/%04d 原节点被覆盖：ino=%d ok=%v", i, ino, ok)
			}
		}
		if tr.DirEntryCount("/src") != n || tr.DirEntryCount("/dst") != n {
			t.Fatalf("目录项计数错误：src=%d dst=%d", tr.DirEntryCount("/src"), tr.DirEntryCount("/dst"))
		}
		assertAccountingInvariant(t, tr)
	})

	t.Run("1200 个源共用一个已存在目标", func(t *testing.T) {
		tr := New()
		if err := tr.Create("/shared", 999); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if err := tr.Create(fmt.Sprintf("/s/%04d", i), 10+i); err != nil {
				t.Fatal(err)
			}
		}
		before := tr.Snapshot()

		for i := 0; i < n; i++ {
			if err := tr.Rename(fmt.Sprintf("/s/%04d", i), "/shared", false); err != model.ErrInUse {
				t.Fatalf("第 %d 次应明确失败：%v", i, err)
			}
		}
		if after := tr.Snapshot(); !reflect.DeepEqual(before, after) {
			lost, changed := diffMaps(before, after)
			t.Fatalf("共用目标场景发生变化：丢失 %d、改动 %d", lost, changed)
		}
		if ino, ok := tr.Lookup("/shared"); !ok || ino != 999 {
			t.Fatalf("共用目标原文件被静默替换：ino=%d ok=%v", ino, ok)
		}
		for i := 0; i < n; i++ {
			if ino, ok := tr.Lookup(fmt.Sprintf("/s/%04d", i)); !ok || ino != 10+i {
				t.Fatalf("源 /s/%04d 丢失或错位：ino=%d ok=%v", i, ino, ok)
			}
		}
		assertAccountingInvariant(t, tr)
	})
}

// diffMaps 返回 before 中在 after 缺失/值变化的条目数（丢失），以及值变化数。
func diffMaps(before, after map[string]int) (lost, changed int) {
	for k, v := range before {
		av, ok := after[k]
		if !ok {
			lost++
		} else if av != v {
			changed++
		}
	}
	return lost, changed
}

// TestAcceptCrossDirCountAndLatency 在十万级条目树上做跨目录改名：
// 每次成功改名后条目总数与目录项计数必须一致，单次耗时的 p99/中位数 ≤ 20ms。
func TestAcceptCrossDirCountAndLatency(t *testing.T) {
	const total = 100000
	const warmup = 32
	const samples = 300
	const budget = 20 * time.Millisecond

	tr := New()
	for i := 0; i < total; i++ {
		if err := tr.Create(fmt.Sprintf("/work/src/f%06d", i), 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	// 独立预热路径，把 map 增长与缓存预热排除在计时样本外。
	for i := 0; i < warmup; i++ {
		if err := tr.Create(fmt.Sprintf("/warm/w%02d", i), 5000+i); err != nil {
			t.Fatal(err)
		}
		if err := tr.Rename(fmt.Sprintf("/warm/w%02d", i), fmt.Sprintf("/warmout/w%02d", i), false); err != nil {
			t.Fatal(err)
		}
	}

	wantLen := tr.Len()
	if wantLen != 1+total+warmup {
		t.Fatalf("基线条目数=%d", wantLen)
	}

	durations := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		from := fmt.Sprintf("/work/src/f%06d", i)
		to := fmt.Sprintf("/work/dst/f%06d", i)
		start := time.Now()
		err := tr.Rename(from, to, false)
		durations = append(durations, time.Since(start))
		if err != nil {
			t.Fatalf("跨目录改名 %s -> %s 失败：%v", from, to, err)
		}
		if got := tr.Len(); got != wantLen {
			t.Fatalf("第 %d 次改名后 Len=%d，期望 %d（目录项数不一致）", i, got, wantLen)
		}
	}

	median := percentile(durations, 0.50)
	p95 := percentile(durations, 0.95)
	p99 := percentile(durations, 0.99)
	max := durations[0]
	for _, d := range durations[1:] {
		if d > max {
			max = d
		}
	}
	t.Logf("跨目录改名 N=%d 树大小=%d：median=%v p95=%v p99=%v max=%v",
		samples, wantLen, median, p95, p99, max)

	if median > budget {
		t.Fatalf("中位耗时 %v 超过预算 %v", median, budget)
	}
	if p99 > budget {
		t.Fatalf("p99 耗时 %v 超过预算 %v（旧全表扫描实现为 ~300ms 量级）", p99, budget)
	}

	for i := 0; i < samples; i++ {
		if ino, ok := tr.Lookup(fmt.Sprintf("/work/dst/f%06d", i)); !ok || ino != 1000+i {
			t.Fatalf("改名后目标节点号错误：i=%d ino=%d ok=%v", i, ino, ok)
		}
		if _, ok := tr.Lookup(fmt.Sprintf("/work/src/f%06d", i)); ok {
			t.Fatalf("源路径 /work/src/f%06d 应已消失", i)
		}
	}
	if got := tr.DirEntryCount("/work/src"); got != total-samples {
		t.Fatalf("/work/src 直接子项=%d，期望 %d", got, total-samples)
	}
	if got := tr.DirEntryCount("/work/dst"); got != samples {
		t.Fatalf("/work/dst 直接子项=%d，期望 %d", got, samples)
	}
	assertAccountingInvariant(t, tr)
}

// startReader 在测试期间持续并发读取，配合 -race 验证读写安全与状态一致性。
func startReader(t *testing.T, tr *Tree) (stop chan struct{}, done chan struct{}) {
	t.Helper()
	stop = make(chan struct{})
	done = make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = tr.Len()
				_ = tr.Snapshot()
				_, _ = tr.Lookup("/does/not/matter")
			}
		}
	}()
	return stop, done
}

// TestAcceptConcurrentPreExistingTarget 并发对“已存在目标”做不覆盖改名：
// 所有调用都必须明确失败，目标节点号不变，全部源条目完好。
func TestAcceptConcurrentPreExistingTarget(t *testing.T) {
	tr := New()
	const rounds = 8
	const workers = 16
	for r := 0; r < rounds; r++ {
		if err := tr.Create(fmt.Sprintf("/storm/r%03d/t", r), 70000+r); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < workers; i++ {
			if err := tr.Create(fmt.Sprintf("/storm/r%03d/s%02d", r, i), 80000+r*100+i); err != nil {
				t.Fatal(err)
			}
		}
	}

	stop, done := startReader(t, tr)
	var wg sync.WaitGroup
	var rejected, unexpected int64
	for r := 0; r < rounds; r++ {
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(r, i int) {
				defer wg.Done()
				err := tr.Rename(fmt.Sprintf("/storm/r%03d/s%02d", r, i),
					fmt.Sprintf("/storm/r%03d/t", r), false)
				switch err {
				case model.ErrInUse:
					atomic.AddInt64(&rejected, 1)
				case nil:
					atomic.AddInt64(&unexpected, 1)
				default:
					atomic.AddInt64(&unexpected, 1)
					t.Errorf("意外错误：%v", err)
				}
			}(r, i)
		}
	}
	wg.Wait()
	close(stop)
	<-done

	if rejected != int64(rounds*workers) || unexpected != 0 {
		t.Fatalf("拒绝=%d（期望 %d），意外成功/错误=%d", rejected, rounds*workers, unexpected)
	}
	for r := 0; r < rounds; r++ {
		if ino, ok := tr.Lookup(fmt.Sprintf("/storm/r%03d/t", r)); !ok || ino != 70000+r {
			t.Fatalf("轮次 %d 的已存在目标节点号被并发破坏：%d %v", r, ino, ok)
		}
		for i := 0; i < workers; i++ {
			want := 80000 + r*100 + i
			if ino, ok := tr.Lookup(fmt.Sprintf("/storm/r%03d/s%02d", r, i)); !ok || ino != want {
				t.Fatalf("轮次 %d 源 %d 被并发改动：ino=%d ok=%v want=%d", r, i, ino, ok, want)
			}
		}
	}
	assertAccountingInvariant(t, tr)
}

// TestAcceptConcurrentFreshTargetRace 多个源并发改名到同一个尚不存在的目标：
// 原子 check-and-commit 保证恰好一个改名者成功，其余得到 ErrInUse，
// 最终目标节点号一定来自某个源，且只有获胜源路径消失。
func TestAcceptConcurrentFreshTargetRace(t *testing.T) {
	tr := New()
	const sources = 64
	inoSet := map[int]bool{}
	for i := 0; i < sources; i++ {
		ino := 100 + i
		inoSet[ino] = true
		if err := tr.Create(fmt.Sprintf("/race/s%02d", i), ino); err != nil {
			t.Fatal(err)
		}
	}

	stop, done := startReader(t, tr)
	var wg sync.WaitGroup
	var wins, inUse, other int64
	for i := 0; i < sources; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := tr.Rename(fmt.Sprintf("/race/s%02d", i), "/race/dst", false)
			switch {
			case err == nil:
				atomic.AddInt64(&wins, 1)
			case err == model.ErrInUse:
				atomic.AddInt64(&inUse, 1)
			default:
				atomic.AddInt64(&other, 1)
				t.Errorf("意外错误：%v", err)
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	<-done

	if wins != 1 || inUse != sources-1 || other != 0 {
		t.Fatalf("赢家=%d（期望1） ErrInUse=%d（期望%d） 其他=%d", wins, inUse, sources-1, other)
	}
	ino, ok := tr.Lookup("/race/dst")
	if !ok || !inoSet[ino] {
		t.Fatalf("并发改名后 /race/dst 节点号非法：ino=%d ok=%v", ino, ok)
	}
	missing := 0
	for i := 0; i < sources; i++ {
		if _, ok := tr.Lookup(fmt.Sprintf("/race/s%02d", i)); !ok {
			missing++
			if 100+i != ino {
				t.Fatalf("消失的源 i=%d 与获胜节点号 %d 不对应", i, ino)
			}
		} else if 100+i == ino {
			t.Fatalf("获胜源 /race/s%02d 不应仍存在", i)
		}
	}
	if missing != 1 {
		t.Fatalf("应恰好一个源路径消失，实际 %d", missing)
	}
	if got := tr.Len(); got != 1+sources {
		t.Fatalf("并发竞争后 Len=%d，期望 %d（条目数不一致）", got, 1+sources)
	}
	assertAccountingInvariant(t, tr)
}

// TestAcceptConcurrentOverwriteStorm 并发带覆盖改名到同一目标：全部成功，
// 最终目标节点号是某个源节点号，所有源路径消失，计数按覆盖语义收敛。
func TestAcceptConcurrentOverwriteStorm(t *testing.T) {
	tr := New()
	const sources = 64
	if err := tr.Create("/ow/t", 1); err != nil {
		t.Fatal(err)
	}
	inoSet := map[int]bool{}
	for i := 0; i < sources; i++ {
		ino := 100 + i
		inoSet[ino] = true
		if err := tr.Create(fmt.Sprintf("/ow/s%02d", i), ino); err != nil {
			t.Fatal(err)
		}
	}

	stop, done := startReader(t, tr)
	var wg sync.WaitGroup
	var failures int64
	for i := 0; i < sources; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := tr.Rename(fmt.Sprintf("/ow/s%02d", i), "/ow/t", true); err != nil {
				atomic.AddInt64(&failures, 1)
				t.Errorf("覆盖改名失败：%v", err)
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	<-done

	if failures != 0 {
		t.Fatalf("覆盖风暴中有 %d 次失败", failures)
	}
	ino, ok := tr.Lookup("/ow/t")
	if !ok || !inoSet[ino] {
		t.Fatalf("覆盖风暴后目标节点号非法：%d %v", ino, ok)
	}
	for i := 0; i < sources; i++ {
		if _, ok := tr.Lookup(fmt.Sprintf("/ow/s%02d", i)); ok {
			t.Fatalf("源 /ow/s%02d 应已被移走", i)
		}
	}
	if got := tr.Len(); got != 2 {
		t.Fatalf("覆盖收敛后 Len=%d，期望 2（根 + 目标）", got)
	}
	assertAccountingInvariant(t, tr)
}

// TestAcceptLongRunRejectBoundary 在“目标已存在”边界上连续 20000 次
// 不覆盖改名：全部明确失败、状态不变，且延迟首尾不退化、p99 ≤ 20ms。
func TestAcceptLongRunRejectBoundary(t *testing.T) {
	tr := New()
	if err := tr.Create("/long/src", 11); err != nil {
		t.Fatal(err)
	}
	if err := tr.Create("/long/dst", 22); err != nil {
		t.Fatal(err)
	}
	const n = 20000
	samples := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		err := tr.Rename("/long/src", "/long/dst", false)
		samples = append(samples, time.Since(start))
		if err != model.ErrInUse {
			t.Fatalf("第 %d 次边界改名返回 %v，期望 ErrInUse", i, err)
		}
	}
	if tr.Len() != 3 {
		t.Fatalf("长稳后 Len=%d，期望 3", tr.Len())
	}
	if ino, _ := tr.Lookup("/long/dst"); ino != 22 {
		t.Fatalf("长稳后目标节点号=%d，期望 22", ino)
	}
	firstMed := percentile(samples[:n/4], 0.5)
	lastMed := percentile(samples[n*3/4:], 0.5)
	p99 := percentile(samples, 0.99)
	var maxD time.Duration
	for _, d := range samples {
		if d > maxD {
			maxD = d
		}
	}
	t.Logf("边界长稳 n=%d：firstQuarterMed=%v lastQuarterMed=%v p99=%v max=%v",
		n, firstMed, lastMed, p99, maxD)
	if p99 > 20*time.Millisecond {
		t.Fatalf("长稳 p99=%v 超过 20ms 预算", p99)
	}
	if lastMed > 10*firstMed && lastMed > time.Millisecond {
		t.Fatalf("边界长期运行延迟退化：首段中位 %v，末段中位 %v", firstMed, lastMed)
	}
	assertAccountingInvariant(t, tr)
}

// TestAcceptLongRunConcurrentBoundarySoak 16 个 goroutine 在同一目标
// 存在边界上各打 2000 次拒绝改名，race 干净、计数不变、无失败。
func TestAcceptLongRunConcurrentBoundarySoak(t *testing.T) {
	tr := New()
	if err := tr.Create("/soak/src", 1); err != nil {
		t.Fatal(err)
	}
	if err := tr.Create("/soak/dst", 2); err != nil {
		t.Fatal(err)
	}
	const workers = 16
	const perWorker = 2000
	var wg sync.WaitGroup
	var fails atomic.Int64
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := tr.Rename("/soak/src", "/soak/dst", false); err != model.ErrInUse {
					fails.Add(1)
					return
				}
			}
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	if fails.Load() != 0 {
		t.Fatalf("并发长稳出现 %d 次非预期结果", fails.Load())
	}
	if tr.Len() != 3 {
		t.Fatalf("并发长稳后 Len=%d，期望 3", tr.Len())
	}
	t.Logf("并发边界长稳 %d 次调用，wall=%v，单次均值 %v",
		workers*perWorker, wall, wall/(workers*perWorker))
	assertAccountingInvariant(t, tr)
}

// TestAcceptLongRunPingPong 在两个路径间反复覆盖改名 5000 轮：
// 节点号始终跟随移动，条目数与目录项计数不漂移。
func TestAcceptLongRunPingPong(t *testing.T) {
	tr := New()
	if err := tr.Create("/pp/a", 42); err != nil {
		t.Fatal(err)
	}
	if err := tr.Create("/pp/b", 43); err != nil {
		t.Fatal(err)
	}
	const cycles = 5000
	for i := 0; i < cycles; i++ {
		if i%2 == 0 {
			if err := tr.Rename("/pp/a", "/pp/b", true); err != nil {
				t.Fatalf("第 %d 轮 a->b 失败：%v", i, err)
			}
			if ino, ok := tr.Lookup("/pp/b"); !ok || ino != 42 {
				t.Fatalf("第 %d 轮后 /pp/b 节点号=%d ok=%v", i, ino, ok)
			}
			if _, ok := tr.Lookup("/pp/a"); ok {
				t.Fatalf("第 %d 轮后 /pp/a 应消失", i)
			}
		} else {
			if err := tr.Rename("/pp/b", "/pp/a", true); err != nil {
				t.Fatalf("第 %d 轮 b->a 失败：%v", i, err)
			}
			if ino, ok := tr.Lookup("/pp/a"); !ok || ino != 42 {
				t.Fatalf("第 %d 轮后 /pp/a 节点号=%d ok=%v", i, ino, ok)
			}
			if _, ok := tr.Lookup("/pp/b"); ok {
				t.Fatalf("第 %d 轮后 /pp/b 应消失", i)
			}
		}
		if got := tr.DirEntryCount("/pp"); got != 1 {
			t.Fatalf("第 %d 轮 /pp 目录项数=%d，期望 1", i, got)
		}
		if got := tr.Len(); got != 2 {
			t.Fatalf("第 %d 轮 Len=%d，期望 2", i, got)
		}
	}
	assertAccountingInvariant(t, tr)
}

// TestAcceptDirectoryToDirectoryGuard 覆盖骨架既有的目录保护：
// 源与目标都是含后代的显式目录时，覆盖也被拒绝且零改动。
func TestAcceptDirectoryToDirectoryGuard(t *testing.T) {
	tr := New()
	for _, p := range []string{"/d", "/d/f", "/e", "/e/g"} {
		if err := tr.Create(p, map[string]int{"/d": 5, "/d/f": 1, "/e": 6, "/e/g": 2}[p]); err != nil {
			t.Fatal(err)
		}
	}
	before := tr.Snapshot()
	if err := tr.Rename("/d", "/e", true); err != model.ErrInUse {
		t.Fatalf("目录到目录改名应被拒绝：%v", err)
	}
	if after := tr.Snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatal("被拒绝的目录改名改动了状态")
	}
	if ino, _ := tr.Lookup("/d"); ino != 5 {
		t.Fatal("/d 节点号被破坏")
	}
	if ino, _ := tr.Lookup("/e"); ino != 6 {
		t.Fatal("/e 节点号被破坏")
	}
}
