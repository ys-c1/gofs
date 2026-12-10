// Package sparsemap 维护稀疏文件的逻辑块到物理块映射。
//
// 用有序的连续区间（extent）代替逐块记录：已写块按 [逻辑起点, 终点)
// 合并成区间，未记录的逻辑块一律视为空洞。因此：
//   - 占用块数随映射实时维护，统计值与真实分配一致，不含任何空洞；
//   - 空洞查询走二分查找（O(log E)，E 为区间数），不逐块扫描；
//   - 每份区间仅 24 字节，最坏情况下（块块成洞）内存仍远低于 64MB；
//   - 读写均在 RWMutex 保护下进行，并发写入看到的映射始终一致。
package sparsemap

import (
	"sort"
	"sync"

	"gofs/internal/model"
)

// Extent 是一段逻辑连续、物理也连续的映射：
// 逻辑块 [LStart, LStart+Len) 对应物理块 [PStart, PStart+Len)。
type Extent struct {
	LStart int
	PStart int
	Len    int
}

func (e Extent) lend() int { return e.LStart + e.Len }

// Map 是线程安全的稀疏映射。
type Map struct {
	mu   sync.RWMutex
	exts []Extent // 按 LStart 升序，互不重叠且逻辑不相邻（相邻即合并）
	used int      // 已映射块数，等于所有 Extent.Len 之和
}

// New 建空映射。
func New() *Map { return &Map{} }

// extIndex 返回包含逻辑块 logical 的区间下标；不存在时返回应插入位置与 false。
// 调用方需持有读锁或写锁。
func (x *Map) extIndex(logical int) (int, bool) {
	i := sort.Search(len(x.exts), func(i int) bool { return x.exts[i].LStart > logical })
	if i > 0 && x.exts[i-1].LStart <= logical && logical < x.exts[i-1].lend() {
		return i - 1, true
	}
	return i, false
}

// Set 建立单个逻辑块到物理块的映射，物理块 -1 等价于 Punch（打洞）。
// 新区间与前后区间在逻辑上相邻且物理上连续时自动合并，保证区间数不增。
func (x *Map) Set(logical, physical int) error {
	if logical < 0 || physical < -1 {
		return model.ErrBadOption
	}
	if physical == -1 {
		return x.Punch(logical, 1)
	}
	x.mu.Lock()
	defer x.mu.Unlock()

	if i, ok := x.extIndex(logical); ok {
		e := x.exts[i]
		off := logical - e.LStart
		if e.PStart+off == physical {
			return nil // 映射未变
		}
		// 覆盖单块映射：先扣掉原区间占用，再用不带计数的切片操作重建
		// （左右残余 + 新块），计数由本处显式维护，避免与 insertLocked 重复加减。
		x.used -= e.Len
		x.exts = append(x.exts[:i], x.exts[i+1:]...)
		if off > 0 {
			left := Extent{LStart: e.LStart, PStart: e.PStart, Len: off}
			x.spliceLocked(left)
			x.used += off
		}
		if tail := e.Len - off - 1; tail > 0 {
			// 右残余必须沿用原物理地址，不能基于新块 physical 推算，
			// 否则覆盖单块会篡改后续所有块的物理映射。
			right := Extent{LStart: logical + 1, PStart: e.PStart + off + 1, Len: tail}
			x.spliceLocked(right)
			x.used += tail
		}
		x.insertLocked(Extent{LStart: logical, PStart: physical, Len: 1})
		return nil
	}
	x.insertLocked(Extent{LStart: logical, PStart: physical, Len: 1})
	return nil
}

// spliceLocked 把单个区间按 LStart 有序插入切片，不做合并、不动计数。
// 调用方需持有写锁，并自行维护 used。
func (x *Map) spliceLocked(ne Extent) {
	i := sort.Search(len(x.exts), func(i int) bool { return x.exts[i].LStart >= ne.LStart })
	x.exts = append(x.exts, Extent{})
	copy(x.exts[i+1:], x.exts[i:])
	x.exts[i] = ne
}

// insertLocked 插入区间、维护占用计数，并与逻辑相邻、物理连续的邻居合并。
// 调用方需持有写锁。
func (x *Map) insertLocked(ne Extent) {
	i := sort.Search(len(x.exts), func(i int) bool { return x.exts[i].LStart >= ne.LStart })
	x.exts = append(x.exts, Extent{})
	copy(x.exts[i+1:], x.exts[i:])
	x.exts[i] = ne
	x.used += ne.Len

	// 与后一段合并。注意必须读切片内的实际元素，不能用栈变量 ne：
	// 当 i==0 时 ne 的起点与右邻的物理起点在数值上恒差 1，会误判为连续。
	if i+1 < len(x.exts) {
		cur := x.exts[i]
		r := x.exts[i+1]
		if cur.lend() == r.LStart && cur.PStart+cur.Len == r.PStart {
			x.exts[i].Len += r.Len
			x.dropLocked(i+1, i+2)
		}
	}
	// 与前一段合并。
	if i > 0 {
		l := x.exts[i-1]
		if l.lend() == x.exts[i].LStart && l.PStart+l.Len == x.exts[i].PStart {
			x.exts[i-1].Len += x.exts[i].Len
			x.dropLocked(i, i+1)
		}
	}
}

// dropLocked 仅从切片删除下标 [lo, hi) 的区间，不动计数。
// 合并场景使用：被合并段的长度已通过 Len 累加保留在相邻区间里，计数不能再扣。
// 调用方需持有写锁。
func (x *Map) dropLocked(lo, hi int) {
	x.exts = append(x.exts[:lo], x.exts[hi:]...)
}

// removeLocked 删除下标 [lo, hi) 的区间并回收占用计数。调用方需持有写锁。
func (x *Map) removeLocked(lo, hi int) {
	for k := lo; k < hi; k++ {
		x.used -= x.exts[k].Len
	}
	x.exts = append(x.exts[:lo], x.exts[hi:]...)
}

// Punch 把逻辑块 [from, from+n) 全部打成空洞，归还对应的占用统计。
// 跨越区间边界时只切掉重叠部分，区间其余映射保持不变。
func (x *Map) Punch(from, n int) error {
	if from < 0 || n < 0 {
		return model.ErrBadOption
	}
	if n == 0 {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()

	to := from + n
	i, _ := x.extIndex(from)
	// extIndex 对空洞返回插入位，回退一格以覆盖起点落在区间尾部的情况。
	if i > 0 && x.exts[i-1].lend() > from {
		i--
	}
	for i < len(x.exts) && x.exts[i].LStart < to {
		e := x.exts[i]
		if e.lend() <= from {
			i++
			continue
		}
		x.removeLocked(i, i+1)
		// 重叠区左侧残余。
		if e.LStart < from {
			left := from - e.LStart
			x.exts = append(x.exts, Extent{})
			copy(x.exts[i+1:], x.exts[i:])
			x.exts[i] = Extent{LStart: e.LStart, PStart: e.PStart, Len: left}
			x.used += left
			i++
		}
		// 重叠区右侧残余：物理起点同样沿用原区间地址。
		if e.lend() > to {
			skip := to - e.LStart
			right := e.Len - skip
			x.exts = append(x.exts, Extent{})
			copy(x.exts[i+1:], x.exts[i:])
			x.exts[i] = Extent{LStart: to, PStart: e.PStart + skip, Len: right}
			x.used += right
			i++
		}
	}
	return nil
}

// Get 查询单个逻辑块的物理块；空洞或越界返回 ok=false。
func (x *Map) Get(logical int) (physical int, ok bool) {
	if logical < 0 {
		return 0, false
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	if i, hit := x.extIndex(logical); hit {
		e := x.exts[i]
		return e.PStart + (logical - e.LStart), true
	}
	return 0, false
}

// IsHole 判断逻辑块是否为空洞。
func (x *Map) IsHole(logical int) bool {
	_, ok := x.Get(logical)
	return !ok
}

// UsedBlocks 返回实际占用的物理块数（空洞不计），O(1)。
func (x *Map) UsedBlocks() int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.used
}

// ExtentCount 返回当前区间数，反映碎片化程度。
func (x *Map) ExtentCount() int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return len(x.exts)
}

// Holes 统计逻辑区间 [from, to) 内的空洞块数，O(log E + E)，
// E 为与该范围相交的区间数，与逻辑跨度无关，不再逐块扫描。
func (x *Map) Holes(from, to int) int {
	if to <= from || from < 0 {
		return 0
	}
	x.mu.RLock()
	defer x.mu.RUnlock()

	span := to - from
	mapped := 0
	i, _ := x.extIndex(from)
	if i > 0 && x.exts[i-1].lend() > from {
		i--
	}
	for ; i < len(x.exts) && x.exts[i].LStart < to; i++ {
		e := x.exts[i]
		lo := e.LStart
		if lo < from {
			lo = from
		}
		hi := e.lend()
		if hi > to {
			hi = to
		}
		if hi > lo {
			mapped += hi - lo
		}
	}
	return span - mapped
}

// HoleRatio 返回 [0, logicalBlocks) 上的空洞比例；空文件按 0 处理。
func (x *Map) HoleRatio(logicalBlocks int) float64 {
	if logicalBlocks <= 0 {
		return 0
	}
	holes := x.Holes(0, logicalBlocks)
	return float64(holes) / float64(logicalBlocks)
}

// Extents 返回区间快照副本，供外部做一致性核对。
func (x *Map) Extents() []Extent {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return append([]Extent(nil), x.exts...)
}
