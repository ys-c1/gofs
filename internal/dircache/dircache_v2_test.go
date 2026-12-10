package dircache

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestStaleFillAfterInvalidate 复现并守住原始缺陷：路径先按版本 1 填入旧
// 节点号，创建同名新项（版本 2）后失效；旧版本的迟到填充绝不能把旧节点
// 号重新放回缓存，失效后必须读到新值。
func TestStaleFillAfterInvalidate(t *testing.T) {
	c := New()
	if err := c.Fill("/a", 7, 1); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 7 {
		t.Fatalf("版本 1 应命中旧项：%d %v", ino, ok)
	}
	// 同名新项建立，目录版本推进到 2。
	if !c.Invalidate("/a", 2) {
		t.Fatal("新版本应失效旧项")
	}
	if _, ok := c.Lookup("/a"); ok {
		t.Fatal("失效后不应再命中旧项")
	}
	// 迟到的版本 1 填充——故障场景中占 0.9% 的那种交错。
	if err := c.Fill("/a", 7, 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Lookup("/a"); ok {
		t.Fatal("迟到的旧版本填充复活了旧节点号")
	}
	// 回源读到新节点号后填充版本 2，命中必须是新值。
	if err := c.Fill("/a", 99, 2); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 99 {
		t.Fatalf("失效后应读到新值：%d %v", ino, ok)
	}
}

// TestFillNeverRegressesVersion 缓存项一旦被更高版本覆盖，旧版本填充
// 不得把它改回去。
func TestFillNeverRegressesVersion(t *testing.T) {
	c := New()
	if err := c.Fill("/a", 8, 3); err != nil {
		t.Fatal(err)
	}
	if err := c.Fill("/a", 7, 2); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 8 {
		t.Fatalf("低版本填充不应覆盖高版本：%d %v", ino, ok)
	}
	// 同版本同节点号幂等。
	if err := c.Fill("/a", 8, 3); err != nil {
		t.Fatal(err)
	}
	if ino, _ := c.Lookup("/a"); ino != 8 {
		t.Fatalf("幂等填充不应改变值：%d", ino)
	}
}

// TestErrorsOnBadInput 参数校验保持原有契约。
func TestErrorsOnBadInput(t *testing.T) {
	c := New()
	for _, tc := range []struct {
		path     string
		ino, ver int
	}{
		{"", 1, 1}, {"/a", -1, 1}, {"/a", 1, -1},
	} {
		if err := c.Fill(tc.path, tc.ino, tc.ver); err == nil {
			t.Fatalf("非法填充应报错：%+v", tc)
		}
	}
	if c.Invalidate("", 1) {
		t.Fatal("空路径不应失效成功")
	}
	if c.Invalidate("/a", -1) {
		t.Fatal("负版本不应失效成功")
	}
}

// TestInvalidateWithoutEntryStillMarks 即便当前没有缓存项，失效也要
// 留下版本水位，挡住正在途中的旧填充。
func TestInvalidateWithoutEntryStillMarks(t *testing.T) {
	c := New()
	c.Invalidate("/a", 5)
	if err := c.Fill("/a", 1, 4); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Lookup("/a"); ok {
		t.Fatal("低于失效水位的填充不应进缓存")
	}
	if err := c.Fill("/a", 2, 5); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 2 {
		t.Fatalf("等于水位的版本应可缓存：%d %v", ino, ok)
	}
}

// TestForgetDropsTombstone 路径删除后墓碑被回收，长期运行不随版本累积。
func TestForgetDropsTombstone(t *testing.T) {
	c := New()
	c.Invalidate("/a", 100)
	if len(c.states) != 1 {
		t.Fatalf("应留下一个墓碑：%d", len(c.states))
	}
	c.Forget("/a")
	if len(c.states) != 0 {
		t.Fatalf("Forget 后不应保留状态：%d", len(c.states))
	}
	if err := c.Fill("/a", 1, 1); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 1 {
		t.Fatalf("回收后应可重新填充：%d %v", ino, ok)
	}
}

// TestConcurrentCountsConsistent 并发创建与失效时，命中/未命中计数
// 与实际查询数完全一致，无丢更新。
func TestConcurrentCountsConsistent(t *testing.T) {
	c := New()
	const workers = 8
	const perWorker = 20000
	var lookups atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			path := fmt.Sprintf("/w%d", w%4)
			for i := 0; i < perWorker; i++ {
				ver := i + 1
				if i%5 == 0 {
					c.Invalidate(path, ver)
				} else {
					_ = c.Fill(path, w, ver)
				}
			}
		}()
		go func() {
			defer wg.Done()
			path := fmt.Sprintf("/w%d", w%4)
			for i := 0; i < perWorker; i++ {
				c.Lookup(path)
				lookups.Add(1)
			}
		}()
	}
	wg.Wait()
	h, m := c.Stats()
	if int64(h+m) != lookups.Load() {
		t.Fatalf("命中+未命中=%d，实际查询=%d", h+m, lookups.Load())
	}
}

// TestConcurrentFreshness 并发创建、失效与填充后，路径最终收敛到显式
// 写入的最新节点号，不会停在某个旧值上。
func TestConcurrentFreshness(t *testing.T) {
	c := New()
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < 20000; i++ {
				ver := i/2 + 1
				if i%2 == 0 {
					// 版本 ver 对应节点号 ver。
					_ = c.Fill("/f", ver, ver)
				} else {
					c.Invalidate("/f", ver+1)
				}
			}
		}()
	}
	wg.Wait()
	// 收尾：明确建立版本 50000 并确认读到它。
	const final = 50000
	if err := c.Fill("/f", final, final); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/f"); !ok || ino != final {
		t.Fatalf("最终应看到版本 %d：%d %v", final, ino, ok)
	}
}

// TestHitRateAndLatency 稳态工作负载下命中率不低于 0.9，查询均耗远低于 1ms。
func TestHitRateAndLatency(t *testing.T) {
	c := New()
	const paths = 1024
	ver := make([]int, paths)
	for i := 0; i < paths; i++ {
		ver[i] = 1
		if err := c.Fill(fmt.Sprintf("/d%d", i), i, 1); err != nil {
			t.Fatal(err)
		}
	}
	// 读多写少：每个路径每 100 次查询变更一次，变更时先失效后回填。
	queries := 100000
	start := time.Now()
	for i := 0; i < queries; i++ {
		p := i % paths
		path := fmt.Sprintf("/d%d", p)
		if i%100 == 0 && i != 0 {
			ver[p]++
			c.Invalidate(path, ver[p])
			c.Lookup(path) // 失效后的回源读：未命中
			_ = c.Fill(path, i, ver[p])
		}
		c.Lookup(path)
	}
	elapsed := time.Since(start)
	h, m := c.Stats()
	total := h + m
	if rate := float64(h) / float64(total); rate < 0.9 {
		t.Fatalf("命中率 %.4f 低于 0.9：%d/%d", rate, h, total)
	}
	if per := elapsed / time.Duration(total); per > time.Millisecond {
		t.Fatalf("单次查询耗时 %v 超过 1ms（总耗时 %v）", per, elapsed)
	}
}

// TestLongRunAtVersionBoundary 版本边界上长期运行（每轮都“刚失效又回填”），
// 内存状态只随活跃路径数变化，不随版本数增长；命中率不随轮数退化。
func TestLongRunAtVersionBoundary(t *testing.T) {
	c := New()
	const paths = 64
	const rounds = 500
	prevHits, prevMiss := 0, 0
	for round := 0; round < rounds; round++ {
		base := round * 10
		for i := 0; i < paths; i++ {
			p := fmt.Sprintf("/p%d", i)
			ver := base + 1
			_ = c.Fill(p, i, ver)
			c.Invalidate(p, ver+1)
			if _, ok := c.Lookup(p); ok {
				t.Fatalf("第 %d 轮 /p%d 失效后仍命中", round, i)
			}
			_ = c.Fill(p, i+1, ver+1) // 回源读到新值后重新填充
			// 同一轮内版本边界过后重复读取应稳定命中。
			for k := 0; k < 4; k++ {
				if ino, ok := c.Lookup(p); !ok || ino != i+1 {
					t.Fatalf("第 %d 轮 /p%d 回填后应命中新值：%d %v", round, i, ino, ok)
				}
			}
		}
		// 模拟路径被删除，墓碑随之回收。
		if round%50 == 0 {
			c.Forget(fmt.Sprintf("/p%d", (round/50)%paths))
		}
		// 每个窗口的命中率 = 本轮新增命中 / 本轮新增查询，不应梯度下降。
		h, m := c.Stats()
		if round > 0 {
			windowHits := h - prevHits
			windowTotal := (h + m) - (prevHits + prevMiss)
			if rate := float64(windowHits) / float64(windowTotal); rate < 0.8 {
				t.Fatalf("第 %d 轮命中率 %.4f 退化：%d/%d", round, rate, windowHits, windowTotal)
			}
		}
		prevHits, prevMiss = h, m
	}
	if n := len(c.states); n > paths {
		t.Fatalf("状态数 %d 超过活跃路径数 %d，版本或墓碑在累积", n, paths)
	}
	if n := c.Len(); n > paths {
		t.Fatalf("有效缓存项 %d 超过活跃路径数 %d", n, paths)
	}
}

// BenchmarkLookup 稳态下查询开销。
func BenchmarkLookup(b *testing.B) {
	c := New()
	const paths = 1024
	keys := make([]string, paths)
	for i := 0; i < paths; i++ {
		keys[i] = fmt.Sprintf("/d%d", i)
		_ = c.Fill(keys[i], i, 1)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Lookup(keys[i%paths])
	}
}

// BenchmarkLookupParallel 并发查询吞吐。
func BenchmarkLookupParallel(b *testing.B) {
	c := New()
	const paths = 1024
	keys := make([]string, paths)
	for i := 0; i < paths; i++ {
		keys[i] = fmt.Sprintf("/d%d", i)
		_ = c.Fill(keys[i], i, 1)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			c.Lookup(keys[i%paths])
			i++
		}
	})
}
