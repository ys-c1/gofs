// Package inodecache 做节点缓存与淘汰。
//
// 朴素 LFU/LRU 在容量小于热点集合时会把刚被淘汰的热点项反复换入换出，
// 导致大量不必要的元数据回查。这里采用频率准入（TinyLFU 思路）：
//
//   - 用固定大小的频率速写（4 行 × 16384 个 4bit 计数）记录访问频率，
//     计数定期减半，因此内存与访问历史长度无关，长期运行不增长；
//   - 淘汰时在 LRU 尾部抽样 8 个候选，取频率最低（同频率取最久未用）的项；
//   - 只有候选频率严格高于被淘汰项（或缓存里全是从未被命中的项）时才准入，
//     一次性扫描的冷节点不会把热点挤出去；
//   - 被淘汰的节点进入大小固定的“幽灵”表，若在短期内又被访问，记为一次
//     无用淘汰，便于观测。
//
// 于是容量为 N 时，前 N 个热点常驻，第 N+1 个热点只在每次访问时回查，
// 不会引发换入换出抖动；所有统计在锁内更新，并发下计数准确。
package inodecache

import (
	"container/list"
	"sync"
)

const (
	sketchRows     = 4
	sketchWidth    = 16384 // 必须是 2 的幂
	sketchAgeAfter = sketchWidth * 10
	sketchMaxCount = 15 // 4bit 饱和计数
	sampleSize     = 8  // 淘汰时抽样的 LRU 尾部长度

	entryBytes      = 96 // 每个缓存项的近似常驻开销
	ghostEntryBytes = 16 // 幽灵表每项近似开销
	cacheOverhead   = 256
)

// Node 是缓存项。
type Node struct {
	ID   int
	Size int64
	Uses int
}

// Stats 是缓存统计，所有字段在并发访问下也保持一致。
type Stats struct {
	Lookups          int // Get 调用次数
	Hits             int // 命中次数
	Misses           int // 未命中次数，即回查元数据的次数
	Insertions       int // 实际写入缓存的次数
	Evictions        int // 真正的淘汰次数（不含未准入）
	UselessEvictions int // 淘汰后在幽灵期内又被访问的次数
	Rejections       int // 因频率不足而未准入的次数
	Entries          int // 当前缓存项数
}

type entry struct {
	id   int
	size int64
	uses int
	el   *list.Element
}

// Cache 是定容、并发安全的节点缓存。
type Cache struct {
	mu       sync.Mutex
	capacity int
	nodes    map[int]*entry
	lru      *list.List // 前端为最近使用
	sk       *sketch
	ghost    *ghost
	stats    Stats
}

// New 建缓存，capacity 为可容纳的节点数。
func New(capacity int) *Cache {
	if capacity <= 0 {
		capacity = 1
	}
	g := capacity * 8
	if g < 64 {
		g = 64
	}
	if g > 4096 {
		g = 4096
	}
	return &Cache{
		capacity: capacity,
		nodes:    make(map[int]*entry, capacity),
		lru:      list.New(),
		sk:       newSketch(),
		ghost:    newGhost(g),
	}
}

// Get 命中则增加使用计数，返回节点副本；副本的 ID 恒等于请求的 id。
func (c *Cache) Get(id int) (*Node, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.stats.Lookups++
	c.sk.increment(id)
	if e, ok := c.nodes[id]; ok {
		e.uses++
		c.lru.MoveToFront(e.el)
		c.stats.Hits++
		return &Node{ID: e.id, Size: e.size, Uses: e.uses}, true
	}
	c.stats.Misses++
	if c.ghost.contains(id) {
		c.stats.UselessEvictions++
		c.ghost.remove(id)
	}
	return nil, false
}

// Put 写入。缓存已满时按频率准入并淘汰频率最低的项，返回被淘汰的 id
// 与是否发生了淘汰；若新项频率不足以替换任何项则不写入，返回 (0, false)。
// 重复写入只更新大小与使用计数，不改变频率。
func (c *Cache) Put(n *Node) (int, bool) {
	if n == nil || n.ID < 0 {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if e, ok := c.nodes[n.ID]; ok {
		e.size = n.Size
		if n.Uses > 0 {
			e.uses = n.Uses
		}
		return 0, false
	}

	if len(c.nodes) < c.capacity {
		c.insert(n.ID, n.Size, n.Uses)
		return 0, false
	}

	// 在 LRU 尾部抽样，选出频率最低的候选。
	var victim *entry
	bestFreq := 0
	sampled := 0
	for el := c.lru.Back(); el != nil && sampled < sampleSize; el = el.Prev() {
		e := el.Value.(*entry)
		f := c.sk.estimate(e.id)
		if victim == nil || f < bestFreq {
			victim, bestFreq = e, f
		}
		sampled++
	}
	if victim == nil {
		return 0, false
	}

	candFreq := c.sk.estimate(n.ID)
	// 全为从未命中的项时允许首次填充；否则要求候选严格更热。
	if candFreq <= bestFreq && bestFreq > 0 {
		c.stats.Rejections++
		return 0, false
	}
	c.lru.Remove(victim.el)
	delete(c.nodes, victim.id)
	c.ghost.add(victim.id)
	c.stats.Evictions++
	c.insert(n.ID, n.Size, n.Uses)
	return victim.id, true
}

func (c *Cache) insert(id int, size int64, uses int) {
	e := &entry{id: id, size: size, uses: uses}
	e.el = c.lru.PushFront(e)
	c.nodes[id] = e
	c.stats.Insertions++
}

// Len 返回缓存条数。
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.nodes)
}

// Cap 返回缓存容量。
func (c *Cache) Cap() int { return c.capacity }

// Stats 返回统计快照。
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Entries = len(c.nodes)
	return s
}

// HitRatio 返回命中率。
func (c *Cache) HitRatio() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stats.Lookups == 0 {
		return 0
	}
	return float64(c.stats.Hits) / float64(c.stats.Lookups)
}

// MemoryBytes 返回缓存常驻内存的近似值。它与访问次数无关，
// 只与容量、幽灵表大小和固定的频率速写有关。
func (c *Cache) MemoryBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(cacheOverhead) +
		int64(sketchRows*sketchWidth) +
		int64(len(c.ghost.ring))*ghostEntryBytes +
		int64(len(c.nodes))*entryBytes
}

// sketch 是固定大小的频率速写，所有操作在 Cache 锁内进行。
type sketch struct {
	rows [sketchRows][sketchWidth]uint8
	age  int
}

func newSketch() *sketch { return &sketch{} }

func sketchIndex(id, row int) int {
	x := uint64(uint32(id))*0x9E3779B97F4A7C15 ^ uint64(row+1)*0xBF58476D1CE4E5B9
	x ^= x >> 32
	return int(x & (sketchWidth - 1))
}

func (s *sketch) increment(id int) {
	for r := 0; r < sketchRows; r++ {
		i := sketchIndex(id, r)
		if s.rows[r][i] < sketchMaxCount {
			s.rows[r][i]++
		}
	}
	s.age++
	if s.age >= sketchAgeAfter {
		s.age >>= 1
		for r := 0; r < sketchRows; r++ {
			for i := 0; i < sketchWidth; i++ {
				s.rows[r][i] >>= 1
			}
		}
	}
}

func (s *sketch) estimate(id int) int {
	min := sketchMaxCount
	for r := 0; r < sketchRows; r++ {
		if v := int(s.rows[r][sketchIndex(id, r)]); v < min {
			min = v
		}
	}
	return min
}

// ghost 是固定大小的“最近被淘汰”集合，用于统计无用淘汰。
type ghost struct {
	m    map[int]struct{}
	ring []int
	pos  int
	n    int
}

func newGhost(size int) *ghost {
	return &ghost{m: make(map[int]struct{}, size), ring: make([]int, size)}
}

func (g *ghost) contains(id int) bool {
	_, ok := g.m[id]
	return ok
}

func (g *ghost) remove(id int) { delete(g.m, id) }

func (g *ghost) add(id int) {
	if _, ok := g.m[id]; ok {
		return
	}
	if g.n == len(g.ring) {
		delete(g.m, g.ring[g.pos])
	} else {
		g.n++
	}
	g.ring[g.pos] = id
	g.m[id] = struct{}{}
	g.pos = (g.pos + 1) % len(g.ring)
}
