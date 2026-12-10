package inodecache

import (
	"sync"
	"testing"
	"time"
)

// 测试用的热点访问序列：容量之外的第 3 个热点被反复访问。
func hotTrace(n int) []int {
	// 5:3:2 的平滑加权轮转，前两个热点占 8/10 的访问。
	weights := [3]int{5, 3, 2}
	total := 10
	cur := [3]int{}
	out := make([]int, 0, n)
	for len(out) < n {
		next := -1
		for i := range weights {
			cur[i] += weights[i]
			if next < 0 || cur[i] > cur[next] {
				next = i
			}
		}
		cur[next] -= total
		out = append(out, next)
	}
	return out
}

// Test回查与无用淘汰上界 对应问题：1200 次访问里 700 次回查、
// 刚淘汰的项在 1 秒内又被访问 400 次。
// 目标：回查 ≤ 240，无用淘汰 ≤ 50。
func Test回查与无用淘汰上界(t *testing.T) {
	trace := hotTrace(1200)
	c := New(2)
	// 先建立两个热点，从 1200 次访问开始计量。
	for i := 0; i < 20; i++ {
		for _, id := range []int{0, 1} {
			c.Get(id)
			c.Put(&Node{ID: id})
		}
	}
	base := c.Stats()
	for _, id := range trace {
		if _, ok := c.Get(id); !ok {
			c.Put(&Node{ID: id})
		}
	}
	s := c.Stats()
	if s.Lookups-base.Lookups != len(trace) {
		t.Fatalf("访问次数统计不对：%d", s.Lookups-base.Lookups)
	}
	if misses := s.Misses - base.Misses; misses > 240 {
		t.Fatalf("回查次数超限：%d > 240（明细 %+v）", misses, s)
	}
	if useless := s.UselessEvictions - base.UselessEvictions; useless > 50 {
		t.Fatalf("无用淘汰超限：%d > 50（明细 %+v）", useless, s)
	}
	if s.Entries != 2 {
		t.Fatalf("常驻项数应为容量 2：%d", s.Entries)
	}
	// 两个最热的项应常驻。
	for _, id := range []int{0, 1} {
		if _, ok := c.Get(id); !ok {
			t.Fatalf("热点 %d 应常驻", id)
		}
	}
}

// Test刚淘汰又访问不抖动 淘汰后立刻再次访问的项，下一次访问应重新准入，
// 且后续访问直接命中，不产生成片的无用淘汰。
func Test刚淘汰又访问不抖动(t *testing.T) {
	c := New(2)
	// 建立两个热点。
	for i := 0; i < 20; i++ {
		c.Get(1)
		c.Put(&Node{ID: 1})
	}
	// 第三个热点被访问一次进入缓存，挤掉一个低频项。
	c.Get(2)
	c.Put(&Node{ID: 2})
	// 大量访问 3，它应当被拒绝准入，且不流窜成灾。
	for i := 0; i < 400; i++ {
		c.Get(3)
		c.Put(&Node{ID: 3})
	}
	s := c.Stats()
	if s.UselessEvictions > 50 {
		t.Fatalf("无用淘汰超限：%d", s.UselessEvictions)
	}
	if s.Rejections == 0 {
		t.Fatalf("冷项 3 不应反复替入：%+v", s)
	}
}

// Test冷扫描不驱逐热点 一次性扫描大量节点时热点保持不变。
func Test冷扫描不驱逐热点(t *testing.T) {
	c := New(4)
	for i := 0; i < 100; i++ {
		for _, id := range []int{10, 11, 12, 13} {
			c.Get(id)
			c.Put(&Node{ID: id})
		}
	}
	before := c.Stats().Entries
	if before != 4 {
		t.Fatalf("缓存应已填满：%d", before)
	}
	for id := 100; id < 1300; id++ { // 单次扫描的冷节点
		c.Get(id)
		c.Put(&Node{ID: id})
	}
	s := c.Stats()
	if s.Evictions > 20 {
		t.Fatalf("扫描不应造成大量淘汰：%d", s.Evictions)
	}
	if s.Entries != before {
		t.Fatalf("缓存应保持填满：%d != %d", s.Entries, before)
	}
	for _, id := range []int{10, 11, 12} {
		if _, ok := c.Get(id); !ok {
			t.Fatalf("热点 %d 被扫描挤掉", id)
		}
	}
}

// Test长时间容量边界 热点数 = 容量 + 1 时长跑，内存不增长、不异常。
func Test长时间容量边界(t *testing.T) {
	c := New(2)
	trace := hotTrace(120000)
	// 先填满缓存，再测长期运行的常驻内存。
	for _, id := range []int{0, 1} {
		c.Get(id)
		c.Put(&Node{ID: id})
	}
	mem := c.MemoryBytes()
	for i, id := range trace {
		if _, ok := c.Get(id); !ok {
			c.Put(&Node{ID: id})
		}
		if i%1000 == 0 && i > 0 {
			if got := c.MemoryBytes(); got != mem {
				t.Fatalf("第 %d 次访问后常驻内存变化：%d != %d", i, got, mem)
			}
		}
	}
	s := c.Stats()
	if s.Entries != 2 {
		t.Fatalf("长期运行后容量异常：%d", s.Entries)
	}
	if s.Evictions > 50 || s.UselessEvictions > 50 {
		t.Fatalf("长期运行淘汰异常：%+v", s)
	}
}

// Test内存上界 常驻内存不超过 200MB。
func Test内存上界(t *testing.T) {
	for _, capacity := range []int{1, 2, 1000, 100000} {
		c := New(capacity)
		if mem := c.MemoryBytes(); mem > 200<<20 {
			t.Fatalf("capacity=%d 常驻内存超限：%d", capacity, mem)
		}
	}
}

// Test单次查节点耗时 单次 Get 不超过 3ms。
func Test单次查节点耗时(t *testing.T) {
	c := New(1000)
	for i := 0; i < 1000; i++ {
		c.Put(&Node{ID: i, Size: int64(i)})
	}
	start := time.Now()
	const n = 100000
	for i := 0; i < n; i++ {
		c.Get(i % 1000)
	}
	per := time.Since(start) / n
	if per > 3*time.Millisecond {
		t.Fatalf("单次查询过慢：%v", per)
	}
}

// Test节点号一致 命中的节点号必然等于请求的节点号。
func Test节点号一致(t *testing.T) {
	c := New(8)
	for id := 0; id < 64; id++ {
		c.Get(id)
		c.Put(&Node{ID: id, Size: int64(id * 10)})
	}
	for id := 0; id < 64; id++ {
		n, ok := c.Get(id)
		if !ok {
			continue
		}
		if n.ID != id {
			t.Fatalf("节点号不一致：请求 %d 得到 %d", id, n.ID)
		}
	}
}

// Test并发淘汰计数 并发查节点时淘汰与命中计数准确。
func Test并发淘汰计数(t *testing.T) {
	c := New(4)
	const workers = 16
	const perWorker = 5000
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := (w*7 + i) % 20
				if _, ok := c.Get(id); !ok {
					c.Put(&Node{ID: id})
				}
			}
		}(w)
	}
	wg.Wait()
	s := c.Stats()
	if want := workers * perWorker; s.Lookups != want {
		t.Fatalf("并发访问计数丢失：%d != %d", s.Lookups, want)
	}
	if s.Hits+s.Misses != s.Lookups {
		t.Fatalf("命中与未命中之和应等于访问次数：%+v", s)
	}
	if s.Entries != 4 || s.Entries != c.Len() {
		t.Fatalf("并发后容量异常：entries=%d len=%d", s.Entries, c.Len())
	}
	if s.Evictions > s.Insertions {
		t.Fatalf("淘汰次数不应超过写入次数：%+v", s)
	}
}

// Test并发只读写不崩 简单的 race 冒烟测试。
func Test并发GetPut(t *testing.T) {
	c := New(2)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				id := (i + w) % 3
				c.Get(id)
				c.Put(&Node{ID: id})
				_ = c.Len()
				_ = c.MemoryBytes()
			}
		}(w)
	}
	wg.Wait()
	if got := c.Len(); got > 2 {
		t.Fatalf("容量越界：%d", got)
	}
}
