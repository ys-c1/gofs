package sparse

import (
	"math"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// TestUsedDedupesAndIgnoresInvalid 覆盖区间并集口径：
// 重叠、相接、乱序只计一次，非法区间忽略，空集为 0。
func TestUsedDedupesAndIgnoresInvalid(t *testing.T) {
	es := []Extent{{Start: 300, Len: 100}, {Start: 0, Len: 100}, {Start: 50, Len: 100}}
	if got := Used(es); got != 250 {
		t.Fatalf("占用应为 250：%d", got)
	}
	if got := Used([]Extent{{Start: 0, Len: 10}, {Start: 10, Len: 5}}); got != 15 {
		t.Fatalf("相接区间应合并：%d", got)
	}
	if got := Used([]Extent{{Start: -1, Len: 10}, {Start: 5, Len: 0}, {Start: 20, Len: 4}}); got != 4 {
		t.Fatalf("非法区间应忽略：%d", got)
	}
	if Used(nil) != 0 {
		t.Fatal("空集合应为 0")
	}
	// 完全重叠：最大区间长度。
	if got := Used([]Extent{{Start: 0, Len: 900}, {Start: 100, Len: 200}}); got != 900 {
		t.Fatalf("包含关系应按最大计：%d", got)
	}
}

// TestUsedNoOverflow 让区间跨度逼近 int64 边界，确认不会出现负数或回绕。
func TestUsedNoOverflow(t *testing.T) {
	es := []Extent{{Start: math.MaxInt64 - 10, Len: 10}, {Start: 0, Len: math.MaxInt64 / 2}}
	got := Used(es)
	if got < 0 {
		t.Fatalf("占用不得为负：%d", got)
	}
	if want := int64(math.MaxInt64/2) + 10; got != want {
		t.Fatalf("占用应为 %d：%d", want, got)
	}
}

// TestSparsityBoundary 覆盖 0.95 边界附近的取值与夹取。
func TestSparsityBoundary(t *testing.T) {
	// 逻辑 100GB，占用 5GB = 0.95 空洞。
	if s := Sparsity(100<<30, 5<<30); s != BoundarySparsity {
		t.Fatalf("空洞比例应为 0.95：%v", s)
	}
	if s := Sparsity(100, 200); s != 0 {
		t.Fatalf("占用超过逻辑大小应夹到 0：%v", s)
	}
	if s := Sparsity(100, -5); s != 1 {
		t.Fatalf("负占用应夹到满空洞：%v", s)
	}
	if Sparsity(0, 10) != 0 {
		t.Fatal("零大小应为 0")
	}
}

// TestMappedBytesOvercounts 证明旧口径会把空洞算成占用，而 Used 不会。
func TestMappedBytesOvercounts(t *testing.T) {
	const size = 8_000_000_000
	const bs = 4096
	if mapped := MappedBytes(size, bs); mapped != 8_000_000_000 {
		t.Fatalf("旧口径应把 8GB 全算作占用：%d", mapped)
	}
	// 真实只写了 1MB，其余 7.999GB 是空洞。
	used := Used([]Extent{{Start: 0, Len: 1_000_000}})
	if used != 1_000_000 {
		t.Fatalf("真实占用应为 1MB：%d", used)
	}
	if s := Sparsity(size, used); s < 0.99 {
		t.Fatalf("8GB 只写 1MB 空洞比例应 >0.99：%v", s)
	}
}

// TestMergeAndSubtract 覆盖长期运行依赖的规范化与挖洞。
func TestMergeAndSubtract(t *testing.T) {
	merged := Merge([]Extent{{Start: 10, Len: 5}, {Start: 0, Len: 5}, {Start: 20, Len: 1}, {Start: 3, Len: 4}})
	if len(merged) != 3 || merged[0].Start != 0 || merged[0].Len != 7 ||
		merged[1].Start != 10 || merged[1].Len != 5 || merged[2].Start != 20 || merged[2].Len != 1 {
		t.Fatalf("重叠应合并、不相接应保留：%v", merged)
	}
	rest := Subtract([]Extent{{Start: 0, Len: 100}}, 30, 60)
	if len(rest) != 2 || rest[0].Len != 30 || rest[1].Start != 60 || rest[1].Len != 40 {
		t.Fatalf("挖洞结果不对：%v", rest)
	}
	if got := Cut([]Extent{{Start: 0, Len: 100}}, 50); len(got) != 1 || got[0].Len != 50 {
		t.Fatalf("截断应保留前缀：%v", got)
	}
	if got := Cut([]Extent{{Start: 0, Len: 100}}, 0); len(got) != 0 {
		t.Fatalf("截断到 0 应清空：%v", got)
	}
}

// TestFileDeleteFreesImmediately 是事故核心场景：
// 8GB 空洞文件只写 1MB，占用必须报 1MB 而不是 8GB；删除后立即归零。
func TestFileDeleteFreesImmediately(t *testing.T) {
	sys, err := NewSystem(8 << 30)
	if err != nil {
		t.Fatal(err)
	}
	f, err := sys.Create("/sparse.img", 8_000_000_000, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(0, 1_000_000); err != nil {
		t.Fatal(err)
	}
	v := f.View()
	if v.Used != 1_000_000 {
		t.Fatalf("8GB 空洞只写 1MB，占用应为 1MB：%d", v.Used)
	}
	if v.Logical != 8_000_000_000 {
		t.Fatalf("逻辑大小应为 8GB：%d", v.Logical)
	}
	if used := sys.Usage(); used != 1_000_000 {
		t.Fatalf("系统占用应为 1MB：%d", used)
	}
	if s := f.Sparsity(); s < 0.999 {
		t.Fatalf("空洞比例应接近 1：%v", s)
	}

	freed, err := sys.Delete("/sparse.img")
	if err != nil {
		t.Fatal(err)
	}
	if freed != 1_000_000 {
		t.Fatalf("删除应回收 1MB：%d", freed)
	}
	if used := sys.Usage(); used != 0 {
		t.Fatalf("删除后系统占用应立刻为 0：%d", used)
	}
	if rate := sys.ReclaimRate(); rate != 1 {
		t.Fatalf("回收率应为 100%%：%v", rate)
	}
	if err := sys.Verify(); err != nil {
		t.Fatal(err)
	}
}

// TestFileWriteDeleteKeepOthers 确认删除一个文件不影响邻居文件的真实占用。
func TestFileWriteDeleteKeepOthers(t *testing.T) {
	sys, _ := NewSystem(64 << 30)
	a, _ := sys.Create("/a", 8<<30, 4096)
	b, _ := sys.Create("/b", 8<<30, 4096)
	_, _ = a.Write(0, 2<<20)
	_, _ = b.Write(0, 3<<20)
	if got := sys.Usage(); got != 5<<20 {
		t.Fatalf("总占用应为 5MiB：%d", got)
	}
	if _, err := sys.Delete("/a"); err != nil {
		t.Fatal(err)
	}
	if got := sys.Usage(); got != 3<<20 {
		t.Fatalf("删除 /a 后应剩 3MiB：%d", got)
	}
}

// TestTruncateSparseShrink 确认缩小只回收真实占用，扩大只增逻辑大小。
func TestTruncateSparseShrink(t *testing.T) {
	f, _ := NewFile(8<<30, 4096, []Extent{{Start: 0, Len: 4 << 20}})
	v, err := f.Truncate(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if v.Used != 1<<20 || v.Logical != 1<<20 {
		t.Fatalf("截断后占用/逻辑应为 1MiB：%+v", v)
	}
	v, err = f.Truncate(8 << 30)
	if err != nil {
		t.Fatal(err)
	}
	if v.Logical != 8<<30 || v.Used != 1<<20 {
		t.Fatalf("扩大只应增加逻辑大小：%+v", v)
	}
	if s := f.Sparsity(); s < 0.999 {
		t.Fatalf("空洞比例应接近 1：%v", s)
	}
}

// TestStatsLatencyUnder10ms 在大量文件/区间下测一次全量占用统计的墙钟。
func TestStatsLatencyUnder10ms(t *testing.T) {
	sys, _ := NewSystem(1 << 40)
	const files = 256
	const extentsPerFile = 32
	for i := 0; i < files; i++ {
		f, err := sys.Create(pathN(i), 8<<30, 4096)
		if err != nil {
			t.Fatal(err)
		}
		for j := 0; j < extentsPerFile; j++ {
			if _, err := f.Write(int64(j)*1<<20, 4096); err != nil {
				t.Fatal(err)
			}
		}
	}
	var worst time.Duration
	for i := 0; i < 50; i++ {
		_, d := sys.UsageTimed()
		if d > worst {
			worst = d
		}
	}
	if worst > StatsLatencyLimit {
		t.Fatalf("统计最坏耗时 %v 超过 10ms", worst)
	}
}

func pathN(i int) string {
	return "/f" + itoa(i)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 0, 8)
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}

// TestReclaimerFiveSecondDeadline 确认延迟回收时限不超过 5 秒且到点必回收。
func TestReclaimerFiveSecondDeadline(t *testing.T) {
	r, err := NewReclaimer(ReclaimDeadline)
	if err != nil {
		t.Fatal(err)
	}
	if r.Deadline() != 5*time.Second {
		t.Fatalf("时限应为 5s：%v", r.Deadline())
	}
	// 超过 5 秒的时限是非法配置。
	if _, err := NewReclaimer(6 * time.Second); err != model.ErrBadOption {
		t.Fatal("超过 5s 的时限应报错")
	}
	base := time.Unix(1_700_000_000, 0)
	if err := r.Schedule(Pending{Path: "/a", Bytes: 1 << 20, At: base}); err != nil {
		t.Fatal(err)
	}
	if got := r.Due(base.Add(5*time.Second - time.Millisecond)); len(got) != 0 {
		t.Fatalf("未到 5 秒不应回收：%v", got)
	}
	got := r.Due(base.Add(5 * time.Second))
	if len(got) != 1 || got[0].Path != "/a" || got[0].Bytes != 1<<20 {
		t.Fatalf("第 5 秒必须回收：%v", got)
	}
	if r.Pending() != 0 {
		t.Fatalf("回收后队列应为空：%d", r.Pending())
	}
}

// TestReclaimerShorterDeadlineAllowed 确认快照/硬链接路径可以配更短时限。
func TestReclaimerShorterDeadlineAllowed(t *testing.T) {
	r, err := NewReclaimer(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = r.Schedule(Pending{Path: "/x", Bytes: 4096, At: now})
	if due := r.Due(now.Add(time.Second)); len(due) != 1 {
		t.Fatalf("1s 时限应在 1s 时回收：%v", due)
	}
}

// TestConcurrentWriteAndDelete 并发写删时统计与回收计数必须正确。
func TestConcurrentWriteAndDelete(t *testing.T) {
	sys, _ := NewSystem(1 << 40)
	const goroutines = 16
	const iterations = 200

	var wg sync.WaitGroup
	var ops atomic.Int64
	var fail atomic.Int64
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				path := "/g" + itoa(g) + "-" + itoa(i)
				f, err := sys.Create(path, 8<<30, 4096)
				if err != nil {
					fail.Add(1)
					continue
				}
				if _, err := f.Write(int64(i)*4096, 4096); err != nil {
					fail.Add(1)
					continue
				}
				// 写后立刻读视图：占用必须恰为 4096。
				if v := f.View(); v.Used != 4096 {
					fail.Add(1)
				}
				if _, err := sys.Delete(path); err != nil {
					fail.Add(1)
				}
				ops.Add(2)
			}
		}(g)
	}
	wg.Wait()
	if fail.Load() != 0 {
		t.Fatalf("并发写删出现 %d 次错误", fail.Load())
	}

	if got := sys.Usage(); got != 0 {
		t.Fatalf("全部删除后系统占用应为 0：%d", got)
	}
	if sys.Files() != 0 {
		t.Fatalf("删除后不应残留文件：%d", sys.Files())
	}
	if rate := sys.ReclaimRate(); rate != 1 {
		t.Fatalf("回收率应为 100%%：%v", rate)
	}
	if err := sys.Verify(); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteRacesWithWrite 删除与写入竞争时，删除返回后系统占用必须为 0；
// 并发中落在删除之前的写入可以被接受，落在删除之后的写入必须一律返回
// ErrNotFound，不能在删除后把占用加回来。
func TestDeleteRacesWithWrite(t *testing.T) {
	for round := 0; round < 100; round++ {
		sys, _ := NewSystem(1 << 40)
		f, err := sys.Create("/race", 1<<30, 4096)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(0, 4096); err != nil {
			t.Fatal(err)
		}
		var deleted atomic.Bool
		var wg sync.WaitGroup
		var postDeleteOK atomic.Int64
		var preDeleteOK atomic.Int64
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				_, err := f.Write(int64(i+1)*4096, 4096)
				if err != nil {
					continue
				}
				if deleted.Load() {
					postDeleteOK.Add(1)
				} else {
					preDeleteOK.Add(1)
				}
			}
		}()
		if _, err := sys.Delete("/race"); err != nil {
			t.Fatal(err)
		}
		deleted.Store(true)
		// 删除返回那一刻，占用必须已经归零。
		if used := sys.Usage(); used != 0 {
			t.Fatalf("第 %d 轮：删除返回后占用应为 0：%d", round, used)
		}
		wg.Wait()
		// 删除后不应再有成功的写入。
		if postDeleteOK.Load() != 0 {
			t.Fatalf("第 %d 轮：删除后仍有 %d 次写入成功", round, postDeleteOK.Load())
		}
		if used := sys.Usage(); used != 0 {
			t.Fatalf("第 %d 轮：竞争写入后占用漂回：%d", round, used)
		}
	}
}

// TestConcurrentReadersSeeConsistentView 写删进行时读者拿到的 View 必须自洽：
// Used == Used(Extents)，且不为负；不允许读到布局已删、占用未减的中间态。
func TestConcurrentReadersSeeConsistentView(t *testing.T) {
	sys, _ := NewSystem(1 << 40)
	f, err := sys.Create("/hot", 8<<30, 4096)
	if err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var bad atomic.Int64
	var wg sync.WaitGroup

	// 写者持续写入/回收相邻区间。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5000; i++ {
			_, _ = f.Write(int64(i%1024)*4096, 4096)
			if i%3 == 0 {
				_, _ = f.Free(int64((i-1)%1024)*4096, 4096)
			}
		}
		stop.Store(true)
	}()
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				v := f.View()
				if v.Used < 0 || v.Used != Used(v.Extents) {
					bad.Add(1)
				}
				if sys.Usage() < 0 {
					bad.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("并发读者观察到 %d 次不自洽视图", bad.Load())
	}
	if err := sys.Verify(); err != nil {
		t.Fatal(err)
	}
}

// TestBoundarySparsityLongRun 在 0.95 空洞边界长期反复写删，指标不漂移、
// 区间集合不累积、占用不为负。
func TestBoundarySparsityLongRun(t *testing.T) {
	const logical = int64(100 << 30) // 100GB
	const usedTarget = logical / 20  // 5GB → 0.95
	const bs = 4096
	sys, _ := NewSystem(200 << 30)
	f, _ := sys.Create("/bs", logical, bs)

	// 先铺满 5GB 真实占用（按大区间写，模拟从未被回收的稳定数据）。
	_, err := f.Write(0, usedTarget)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(42))
	var maxExt int
	for i := 0; i < 20000; i++ {
		// 每轮在 [0,5GB) 内挖一个洞再补一块等量数据，占用守恒。
		start := rng.Int63n(usedTarget/bs) * bs
		length := int64(rng.Intn(8)+1) * bs
		if _, err := f.Free(start, length); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(start, length); err != nil {
			t.Fatal(err)
		}
		if got := f.Used(); got != usedTarget {
			t.Fatalf("第 %d 轮占用漂移：%d != %d", i, got, usedTarget)
		}
		if s := f.Sparsity(); math.Abs(s-BoundarySparsity) > 1e-9 {
			t.Fatalf("第 %d 轮空洞比例漂移：%v", i, s)
		}
		v := f.View()
		if len(v.Extents) > maxExt {
			maxExt = len(v.Extents)
		}
		// 区间数不超过真实碎片上界（每块最多一段，这里取保守上界）。
		if len(v.Extents) > int(usedTarget/bs)+1 {
			t.Fatalf("第 %d 轮区间数异常累积：%d", i, len(v.Extents))
		}
	}
	if err := sys.Verify(); err != nil {
		t.Fatal(err)
	}
	if _, extents, _ := sys.Recompute(); extents > int64(usedTarget/bs)+1 {
		t.Fatalf("重算区间数异常：%d", extents)
	}
}

// TestExtremes 覆盖零长、越界、全空洞、全满等极端输入。
func TestExtremes(t *testing.T) {
	f, err := NewFile(0, 4096, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := f.View(); v.Used != 0 || v.Logical != 0 {
		t.Fatalf("空文件应为零：%+v", v)
	}
	if _, err := f.Write(0, 0); err != model.ErrBadOption {
		t.Fatal("零长写应报错")
	}
	// 全空洞：逻辑 8GB、占用 0。
	f2, _ := NewFile(8<<30, 4096, nil)
	if s := f2.Sparsity(); s != 1 {
		t.Fatalf("全空洞比例应为 1：%v", s)
	}
	// 全满：占用等于逻辑大小。
	f3, _ := NewFile(8<<30, 4096, []Extent{{Start: 0, Len: 8 << 30}})
	if s := f3.Sparsity(); s != 0 {
		t.Fatalf("全满比例应为 0：%v", s)
	}
}

// TestSortedExtentInvariant 确认 View 返回的区间始终有序且不相接。
func TestSortedExtentInvariant(t *testing.T) {
	f, _ := NewFile(1<<26, 4096, nil)
	_, _ = f.Write(4096*10, 4096)
	_, _ = f.Write(0, 4096)
	_, _ = f.Write(4096*5, 4096)
	v := f.View()
	if !sort.SliceIsSorted(v.Extents, func(i, j int) bool { return v.Extents[i].Start < v.Extents[j].Start }) {
		t.Fatalf("区间应有序：%v", v.Extents)
	}
	for i := 1; i < len(v.Extents); i++ {
		if v.Extents[i].Start <= v.Extents[i-1].End() {
			t.Fatalf("区间不应重叠或相接：%v", v.Extents)
		}
	}
	for _, e := range v.Extents {
		if e.End() > v.Logical {
			t.Fatalf("区间越界：%v > %d", e, v.Logical)
		}
	}
}

// TestStatsAfterDeleteWithinFiveSeconds 用真实时钟证明删除后 5 秒内统计归零，
// 且回收率恰为 100%。
func TestStatsAfterDeleteWithinFiveSeconds(t *testing.T) {
	sys, _ := NewSystem(8 << 30)
	f, _ := sys.Create("/big", 8_000_000_000, 4096)
	_, _ = f.Write(0, 1_000_000)
	if used := sys.Usage(); used != 1_000_000 {
		t.Fatalf("删除前占用应为 1MB：%d", used)
	}
	begin := time.Now()
	if _, err := sys.Delete("/big"); err != nil {
		t.Fatal(err)
	}
	// 同步删除路径：统计在删除返回的那一刻就必须为 0。
	if used := sys.Usage(); used != 0 {
		t.Fatalf("删除返回后占用应为 0：%d", used)
	}
	// 延迟路径也要在 5 秒内完成（这里直接验证时限，不真睡 5 秒）。
	r, _ := NewReclaimer(ReclaimDeadline)
	_ = r.Schedule(Pending{Path: "/big", Bytes: 1_000_000, At: begin})
	due := r.Due(begin.Add(ReclaimDeadline))
	if len(due) != 1 {
		t.Fatalf("延迟回收在 5 秒内应到期：%v", due)
	}
}
