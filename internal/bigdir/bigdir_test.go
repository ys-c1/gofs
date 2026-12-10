package bigdir

import (
	"math/rand"
	"runtime"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

func TestCreateLookupDelete(t *testing.T) {
	d := New()
	if d.Len() != 0 {
		t.Fatal("新目录应为空")
	}
	if err := d.Create("a", 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Create("b", 2); err != nil {
		t.Fatal(err)
	}
	if err := d.Create("a", 99); err != ErrExists {
		t.Fatalf("同名创建应返回 ErrExists，实际 %v", err)
	}
	if v, err := d.Lookup("a"); err != nil || v != 1 {
		t.Fatalf("查找 a 应为节点 1：%d %v", v, err)
	}
	if v, err := d.Lookup("b"); err != nil || v != 2 {
		t.Fatalf("查找 b 应为节点 2：%d %v", v, err)
	}
	if _, err := d.Lookup("missing"); err != model.ErrNotFound {
		t.Fatalf("不存在应 ErrNotFound：%v", err)
	}
	if err := d.Create("", 1); err != model.ErrBadOption {
		t.Fatalf("空名字应参数非法：%v", err)
	}
	if err := d.Create("x", -1); err != model.ErrBadOption {
		t.Fatalf("负节点号应参数非法：%v", err)
	}
	if long := string(make([]byte, MaxNameLen+1)); len(long) == MaxNameLen+1 {
		// 构造 256 字节名字（make 的零字节也合法，长度是这里唯一关注点）。
		if err := d.Create(long, 1); err != model.ErrBadOption {
			t.Fatalf("超长名字应参数非法：%v", err)
		}
	}
	if err := d.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Lookup("a"); err != model.ErrNotFound {
		t.Fatalf("删除后应查不到：%v", err)
	}
	if err := d.Delete("a"); err != model.ErrNotFound {
		t.Fatalf("重复删除应 ErrNotFound：%v", err)
	}
	if d.Len() != 1 {
		t.Fatalf("删除后应剩 1 项，实际 %d", d.Len())
	}
	snap := d.Snapshot()
	if len(snap) != 1 || snap["b"] != 2 {
		t.Fatalf("快照不对：%v", snap)
	}
}

// TestBoundedChainStructuralCap 用极端小配置强制频繁分裂/合并，
// 验证“叶子链永远短于 SplitAt”是结构不变量而不是概率现象。
func TestBoundedChainStructuralCap(t *testing.T) {
	d := NewWithOptions(Options{
		PrimaryBits: 4, // 16 个根桶，高度聚集
		SplitBits:   2, // 子表 4 桶
		SplitAt:     4, // 链长 4 就分裂
		CollapseAt:  2,
		Seed:        1,
	})
	const n = 4000
	for i := 0; i < n; i++ {
		if err := d.Create(EntryName(i), i); err != nil {
			t.Fatal(err)
		}
		if mc := d.MaxChain(); mc > d.ChainCap() {
			t.Fatalf("插入 %d 后最长链 %d 超过结构上限 %d", i, mc, d.ChainCap())
		}
	}
	if d.SubTables() == 0 || d.MaxDepth() < 1 {
		t.Fatalf("小配置下应实际发生分裂：subtables=%d depth=%d", d.SubTables(), d.MaxDepth())
	}
	// 每轮把偶数序号的名字“删除后同名重建”，项数始终保持 n，
	// 反复触发分裂/合并与链长不变量检查。
	for round := 0; round < 6; round++ {
		for i := 0; i < n; i += 2 {
			name := EntryName(i)
			if err := d.Delete(name); err != nil {
				t.Fatalf("round %d 删除 %s：%v", round, name, err)
			}
			if err := d.Create(name, 100000+round*n+i); err != nil {
				t.Fatalf("round %d 重建 %s：%v", round, name, err)
			}
		}
		if mc := d.MaxChain(); mc > d.ChainCap() {
			t.Fatalf("第 %d 轮 churn 后最长链 %d 超上限 %d", round, mc, d.ChainCap())
		}
	}
	snap := d.Snapshot()
	if d.Len() != len(snap) {
		t.Fatalf("Len=%d 与快照大小 %d 不一致", d.Len(), len(snap))
	}
	for name, ino := range snap {
		got, err := d.Lookup(name)
		if err != nil || got != ino {
			t.Fatalf("快照回查不一致 %s：%d %v（快照 %d）", name, got, err, ino)
		}
	}
	// 全部删光：所有层级都应收缩合并回空根表，不残留子表。
	for i := 0; i < n; i++ {
		_ = d.Delete(EntryName(i))
	}
	if d.Len() != 0 || d.MaxChain() != 0 || d.SubTables() != 0 {
		t.Fatalf("清空后应无项/无链/无子表：len=%d chain=%d subs=%d", d.Len(), d.MaxChain(), d.SubTables())
	}
}

// TestDifferentialRandom 用随机操作流把 bigdir 与 map 参考模型逐条对比，
// 并在小配置（强制分裂合并）下周期性核对完整快照。
func TestDifferentialRandom(t *testing.T) {
	d := NewWithOptions(Options{PrimaryBits: 6, SplitBits: 3, SplitAt: 6, CollapseAt: 3, Seed: 42})
	ref := make(map[string]int)
	rnd := rand.New(rand.NewSource(20261211))
	const keySpace = 3000
	const ops = 120000
	for op := 0; op < ops; op++ {
		i := rnd.Intn(keySpace)
		name := EntryName(i)
		switch rnd.Intn(4) {
		case 0, 1: // Create（约一半）
			ino := rnd.Intn(1_000_000) + 1
			err := d.Create(name, ino)
			if _, ok := ref[name]; ok {
				if err != ErrExists {
					t.Fatalf("op %d：参考模型已有 %s，应 ErrExists，实际 %v", op, name, err)
				}
			} else {
				if err != nil {
					t.Fatalf("op %d：创建 %s 失败：%v", op, name, err)
				}
				ref[name] = ino
			}
		case 2: // Delete
			err := d.Delete(name)
			if _, ok := ref[name]; ok {
				if err != nil {
					t.Fatalf("op %d：删除 %s 失败：%v", op, name, err)
				}
				delete(ref, name)
			} else if err != model.ErrNotFound {
				t.Fatalf("op %d：删除不存在的 %s 应 ErrNotFound，实际 %v", op, name, err)
			}
		case 3: // Lookup
			got, err := d.Lookup(name)
			want, ok := ref[name]
			if ok {
				if err != nil || got != want {
					t.Fatalf("op %d：查 %s 得 %d,%v， want %d", op, name, got, err, want)
				}
			} else if err != model.ErrNotFound {
				t.Fatalf("op %d：查已删 %s 应 ErrNotFound，实际 %d,%v", op, name, got, err)
			}
		}
		if op%5000 == 0 {
			if mc := d.MaxChain(); mc > d.ChainCap() {
				t.Fatalf("op %d：链长 %d 超结构上限 %d", op, mc, d.ChainCap())
			}
			snap := d.Snapshot()
			if len(snap) != len(ref) {
				t.Fatalf("op %d：快照大小 %d != 参考 %d", op, len(snap), len(ref))
			}
			for k, v := range ref {
				if snap[k] != v {
					t.Fatalf("op %d：%s 映射不一致：结构 %d 参考 %d", op, k, snap[k], v)
				}
			}
		}
	}
	snap := d.Snapshot()
	if len(snap) != len(ref) {
		t.Fatalf("最终快照大小 %d != 参考 %d", len(snap), len(ref))
	}
	for k, v := range ref {
		if snap[k] != v {
			t.Fatalf("最终映射不一致 %s：%d != %d", k, snap[k], v)
		}
	}
}

// TestConcurrentSameNameConsistency 复现“多协程并发建同名文件”：
// 恰好一个创建成功，之后所有并发查找都必须拿到同一个节点号。
func TestConcurrentSameNameConsistency(t *testing.T) {
	d := New()
	const g = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins atomic.Int64
	winnerCh := make(chan int, 1)
	for gidx := 0; gidx < g; gidx++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			if err := d.Create("hot-name", 9000+id); err == nil {
				wins.Add(1)
				winnerCh <- 9000 + id
			}
		}(gidx)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("同名并发创建应恰好 1 个成功，实际 %d", wins.Load())
	}
	winner := <-winnerCh

	const readers = 16
	var rwg sync.WaitGroup
	var bad atomic.Int64
	for r := 0; r < readers; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for i := 0; i < 3000; i++ {
				v, err := d.Lookup("hot-name")
				if err != nil || v != winner {
					bad.Add(1)
					t.Errorf("并发读到不一致节点号：v=%d err=%v winner=%d", v, err, winner)
					return
				}
			}
		}()
	}
	rwg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("存在 %d 次不一致读取", bad.Load())
	}
}

// TestConcurrentMixedChurn 是并发创建/删除/查找的压力测试，
// 主要在 -race 下验证无数据竞争；普通模式下验证不 panic、计数自洽。
func TestConcurrentMixedChurn(t *testing.T) {
	d := New()
	const names = 64
	for i := 0; i < names; i++ {
		if err := d.Create(EntryName(i), 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	var ino atomic.Int64
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(id + 100)))
			for !stop.Load() {
				n := rnd.Intn(names)
				name := EntryName(n)
				switch rnd.Intn(3) {
				case 0:
					_ = d.Create(name, int(ino.Add(1)))
				case 1:
					_ = d.Delete(name)
				default:
					_, _ = d.Lookup(name)
				}
			}
		}(w)
	}
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(id + 200)))
			for !stop.Load() {
				_, _ = d.Lookup(EntryName(rnd.Intn(names)))
			}
		}(r)
	}
	time.Sleep(750 * time.Millisecond)
	stop.Store(true)
	wg.Wait()

	snap := d.Snapshot()
	if d.Len() != len(snap) {
		t.Fatalf("Len=%d 与快照 %d 不一致", d.Len(), len(snap))
	}
	for name, inode := range snap {
		got, err := d.Lookup(name)
		if err != nil || got != inode {
			t.Fatalf("静止后回查不一致 %s", name)
		}
	}
}

// TestSLO_FullScale_500k 在题面规模上逐条核对硬指标：
// 50 万项、删除一半后的最长链 ≤40、查找 p99 ≤2ms、结构内存 ≤128MB，
// 并对存活项与已删项做全量回读。
func TestSLO_FullScale_500k(t *testing.T) {
	d := New()
	for i := 0; i < TargetEntries; i++ {
		if err := d.Create(EntryName(i), 1000+i); err != nil {
			t.Fatalf("装载 %d 失败：%v", i, err)
		}
	}
	if d.Len() != TargetEntries {
		t.Fatalf("装载后项数 %d", d.Len())
	}
	if mc := d.MaxChain(); mc > MaxChainLimit {
		t.Fatalf("满载最长链 %d > %d", mc, MaxChainLimit)
	} else if mc > d.ChainCap() {
		t.Fatalf("满载最长链 %d 超过结构上限 %d", mc, d.ChainCap())
	}
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	accounted := d.AccountedBytes()
	t.Logf("满载：MaxChain=%d（结构上限 %d）SubTables=%d Depth=%d Accounted=%.1fMB HeapAlloc=%.1fMB",
		d.MaxChain(), d.ChainCap(), d.SubTables(), d.MaxDepth(),
		float64(accounted)/(1<<20), float64(ms.HeapAlloc)/(1<<20))
	if accounted > MemoryBudget {
		t.Fatalf("结构记账内存 %.1fMB 超过 128MB", float64(accounted)/(1<<20))
	}

	// 事故序列：删除前一半（序号 0..249999）。
	for i := 0; i < TargetEntries/2; i++ {
		if err := d.Delete(EntryName(i)); err != nil {
			t.Fatalf("删除 %d 失败：%v", i, err)
		}
	}
	if d.Len() != TargetEntries/2 {
		t.Fatalf("删半后项数 %d", d.Len())
	}
	if mc := d.MaxChain(); mc > MaxChainLimit {
		t.Fatalf("删半后最长链 %d > %d", mc, MaxChainLimit)
	}
	t.Logf("删半后：MaxChain=%d SubTables=%d Depth=%d Accounted=%.1fMB",
		d.MaxChain(), d.SubTables(), d.MaxDepth(), float64(d.AccountedBytes())/(1<<20))

	// 全量正确性回读：存活的 25 万项节点号必须精确，已删的 25 万项必须 NotFound。
	for i := TargetEntries / 2; i < TargetEntries; i++ {
		v, err := d.Lookup(EntryName(i))
		if err != nil || v != 1000+i {
			t.Fatalf("存活项回读错误 i=%d v=%d err=%v", i, v, err)
		}
	}
	for i := 0; i < TargetEntries/2; i++ {
		if _, err := d.Lookup(EntryName(i)); err != model.ErrNotFound {
			t.Fatalf("已删项应 NotFound i=%d err=%v", i, err)
		}
	}

	// 延迟门：10 万次随机存活项查找，关 GC 避免 STW 干扰分位统计。
	rnd := rand.New(rand.NewSource(42))
	samples := 100000
	ds := make([]time.Duration, samples)
	oldGCPct := debug.SetGCPercent(-1)
	for k := 0; k < samples; k++ {
		i := TargetEntries/2 + rnd.Intn(TargetEntries/2)
		name := EntryName(i)
		start := time.Now()
		_, err := d.Lookup(name)
		ds[k] = time.Since(start)
		if err != nil {
			t.Fatalf("计时查找失败：%v", err)
		}
	}
	debug.SetGCPercent(oldGCPct)
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	p50 := ds[samples/2]
	p99 := ds[int(float64(samples-1)*0.99)]
	p999 := ds[int(float64(samples-1)*0.999)]
	avg := time.Duration(0)
	for _, x := range ds {
		avg += x
	}
	avg /= time.Duration(samples)
	t.Logf("查找延迟 n=%d：avg=%v p50=%v p99=%v p999=%v max=%v（预算 %v）",
		samples, avg, p50, p99, p999, ds[len(ds)-1], LookupBudget)
	if p99 > LookupBudget {
		t.Fatalf("p99 查找耗时 %v 超过预算 %v", p99, LookupBudget)
	}
	if p999 > LookupBudget {
		t.Fatalf("p999 查找耗时 %v 超过预算 %v", p999, LookupBudget)
	}
	if p50 > 100*time.Microsecond {
		t.Fatalf("p50 查找耗时 %v 异常偏高", p50)
	}
}

// TestLongRunAtBoundary 在 50 万项边界上做 24 轮“删旧名+同名建新节点号”
// 的长期 churn，并发读者持续查找；每轮核对链上限、延迟窗口与内存漂移，
// 最后用每名字最新节点号做全量回读。
func TestLongRunAtBoundary(t *testing.T) {
	d := New()
	latest := make([]int, TargetEntries)
	for i := 0; i < TargetEntries; i++ {
		ino := 1000 + i
		latest[i] = ino
		if err := d.Create(EntryName(i), ino); err != nil {
			t.Fatal(err)
		}
	}

	var stop atomic.Bool
	var rwg sync.WaitGroup
	for r := 0; r < 4; r++ {
		rwg.Add(1)
		go func(id int) {
			defer rwg.Done()
			rnd := rand.New(rand.NewSource(int64(900 + id)))
			for !stop.Load() {
				_, _ = d.Lookup(EntryName(rnd.Intn(TargetEntries)))
			}
		}(r)
	}

	const rounds = 24
	const churnPerRound = 12000
	accountedSamples := make([]int64, 0, rounds)
	var worstP99 time.Duration
	rnd := rand.New(rand.NewSource(7))
	for round := 0; round < rounds; round++ {
		perm := rnd.Perm(TargetEntries)[:churnPerRound]
		for _, idx := range perm {
			if err := d.Delete(EntryName(idx)); err != nil {
				t.Fatalf("round %d 删除 %d：%v", round, idx, err)
			}
			ino := 2_000_000 + round*churnPerRound + idx%churnPerRound
			latest[idx] = ino
			if err := d.Create(EntryName(idx), ino); err != nil {
				t.Fatalf("round %d 重建 %d：%v", round, idx, err)
			}
		}
		if d.Len() != TargetEntries {
			t.Fatalf("round %d 后项数 %d", round, d.Len())
		}
		if mc := d.MaxChain(); mc > MaxChainLimit || mc > d.ChainCap() {
			t.Fatalf("round %d 最长链 %d（cap %d）", round, mc, d.ChainCap())
		}
		// 每轮一个 3000 次的延迟窗口。
		win := make([]time.Duration, 3000)
		wr := rand.New(rand.NewSource(int64(round + 1)))
		for k := range win {
			name := EntryName(wr.Intn(TargetEntries))
			s := time.Now()
			_, _ = d.Lookup(name)
			win[k] = time.Since(s)
		}
		sort.Slice(win, func(i, j int) bool { return win[i] < win[j] })
		p99 := win[int(float64(len(win)-1)*0.99)]
		if p99 > LookupBudget {
			t.Fatalf("round %d 窗口 p99=%v 超预算", round, p99)
		}
		if p99 > worstP99 {
			worstP99 = p99
		}
		accountedSamples = append(accountedSamples, d.AccountedBytes())
	}
	stop.Store(true)
	rwg.Wait()

	runtime.GC()
	// 内存漂移：后三分之一轮次中位数 / 前三分之一轮次中位数 ≤ 1.15。
	third := rounds / 3
	first := append([]int64(nil), accountedSamples[:third]...)
	last := append([]int64(nil), accountedSamples[rounds-third:]...)
	sort.Slice(first, func(i, j int) bool { return first[i] < first[j] })
	sort.Slice(last, func(i, j int) bool { return last[i] < last[j] })
	firstMed := first[len(first)/2]
	lastMed := last[len(last)/2]
	drift := float64(lastMed) / float64(firstMed)
	t.Logf("长期 churn：worstWindowP99=%v accounted 首轮=%.1fMB 末轮=%.1fMB 漂移=%.2f SubTables=%d",
		worstP99, float64(accountedSamples[0])/(1<<20), float64(accountedSamples[rounds-1])/(1<<20), drift, d.SubTables())
	if drift > 1.15 {
		t.Fatalf("长期运行内存漂移 %.2f 超过 1.15", drift)
	}
	// 最终全量回读：每个名字都必须读到最近一轮分配的节点号。
	for i := 0; i < TargetEntries; i++ {
		v, err := d.Lookup(EntryName(i))
		if err != nil || v != latest[i] {
			t.Fatalf("长期运行后 %d 节点号不一致：v=%d err=%v want=%d", i, v, err, latest[i])
		}
	}
}
