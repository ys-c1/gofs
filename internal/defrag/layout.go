package defrag

import (
	"sort"

	"gofs/internal/model"
)

// CoalesceExtents 返回合并相邻/重叠区间后的有序副本。
//
// 碎片度口径沿用本包最初的定义 Fragmentation = 区间数 / 区间总长度，
// 但输入必须是“物理上连续的占用游程”：同一个整理批次里被搬到相邻
// 位置的多个段，在物理布局上属于同一条游程，应当合并后再计数，
// 否则会把一次成功的合并误判成区间数不变。
func CoalesceExtents(es []Extent) []Extent {
	if len(es) == 0 {
		return nil
	}
	cp := append([]Extent(nil), es...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Start < cp[j].Start })
	out := make([]Extent, 0, len(cp))
	for _, e := range cp {
		if e.Len <= 0 {
			continue
		}
		if n := len(out); n > 0 && e.Start <= out[n-1].Start+out[n-1].Len {
			end := e.Start + e.Len
			if end > out[n-1].Start+out[n-1].Len {
				out[n-1].Len = end - out[n-1].Start
			}
			continue
		}
		out = append(out, e)
	}
	return out
}

// FreeGaps 返回 [0, total) 内未被 occupied 覆盖的空隙，按起点有序。
func FreeGaps(occupied []Extent, total int64) []Extent {
	runs := CoalesceExtents(occupied)
	var gaps []Extent
	cursor := int64(0)
	for _, e := range runs {
		if e.Start > cursor {
			gaps = append(gaps, Extent{Start: cursor, Len: e.Start - cursor})
		}
		if end := e.Start + e.Len; end > cursor {
			cursor = end
		}
		if cursor >= total {
			return gaps
		}
	}
	if cursor < total {
		gaps = append(gaps, Extent{Start: cursor, Len: total - cursor})
	}
	return gaps
}

// FreeSpaceFragmentation 是空闲空间的外部碎片度：
//
//	1 - 最大空闲游程 / 空闲总量
//
// 0 表示全部空闲连成一条大游程（最容易分配大段）；越接近 1 表示
// 空闲被切成大量小洞。它与 Fragmentation 的“占用游程密度”互补，
// 报告里同时给出，便于诊断“为什么搬了很多段碎片度反而升高”。
func FreeSpaceFragmentation(occupied []Extent, total int64) (degree float64, gaps []Extent) {
	gaps = FreeGaps(occupied, total)
	var freeTotal, maxGap int64
	for _, g := range gaps {
		freeTotal += g.Len
		if g.Len > maxGap {
			maxGap = g.Len
		}
	}
	if freeTotal == 0 {
		return 0, gaps
	}
	return 1 - float64(maxGap)/float64(freeTotal), gaps
}

// Layout 是设备的物理布局：total 为总容量（布局单位），occupied 为
// 各段当前占用区间（允许相邻，Degree 会先做合并）。
type Layout struct {
	Total    int64
	Occupied []Extent
}

// Coalesced 返回合并后的占用游程。
func (l *Layout) Coalesced() []Extent { return CoalesceExtents(l.Occupied) }

// Degree 返回题面口径的碎片度（合并游程数 / 游程总长度）。
func (l *Layout) Degree() float64 { return Fragmentation(l.Coalesced()) }

// FreeDegree 返回空闲空间外部碎片度。
func (l *Layout) FreeDegree() float64 {
	d, _ := FreeSpaceFragmentation(l.Occupied, l.Total)
	return d
}

// Allocator 是带相邻合并的空闲区间分配器（首次适配）。
//
// 整理引擎用它分配“紧凑目的区”：把多个小段的有效数据连续打包到
// 同一条大游程里；源段回收时 Free 会把相邻空隙合并，避免制造新碎片。
type Allocator struct {
	total int64
	free  []Extent
}

// NewAllocator 以 total 容量和初始占用区间构造分配器。
func NewAllocator(total int64, occupied []Extent) *Allocator {
	return &Allocator{total: total, free: FreeGaps(occupied, total)}
}

// FreeExtents 返回空闲区间副本。
func (a *Allocator) FreeExtents() []Extent { return append([]Extent(nil), a.free...) }

// Total 返回设备总容量（布局单位）。
func (a *Allocator) Total() int64 { return a.total }

// Alloc 分配 n 个连续单位，首次适配；失败返回 ErrNoSpace。
func (a *Allocator) Alloc(n int64) (Extent, error) {
	if n <= 0 {
		return Extent{}, model.ErrBadOption
	}
	for i, g := range a.free {
		if g.Len < n {
			continue
		}
		got := Extent{Start: g.Start, Len: n}
		if g.Len == n {
			a.free = append(a.free[:i], a.free[i+1:]...)
		} else {
			a.free[i] = Extent{Start: g.Start + n, Len: g.Len - n}
		}
		return got, nil
	}
	return Extent{}, model.ErrNoSpace
}

// AllocInGap 在指定空闲区间内分配（用于确定性的碎片制造）。
func (a *Allocator) AllocInGap(gapIndex int, n int64, offset int64) (Extent, error) {
	if gapIndex < 0 || gapIndex >= len(a.free) || n <= 0 {
		return Extent{}, model.ErrBadOption
	}
	g := a.free[gapIndex]
	if offset < 0 || offset+n > g.Len {
		return Extent{}, model.ErrNoSpace
	}
	got := Extent{Start: g.Start + offset, Len: n}
	// 用分配结果把该空隙切成至多两段
	rest := make([]Extent, 0, len(a.free)+2)
	for i, x := range a.free {
		if i != gapIndex {
			rest = append(rest, x)
			continue
		}
		if offset > 0 {
			rest = append(rest, Extent{Start: g.Start, Len: offset})
		}
		if offset+n < g.Len {
			rest = append(rest, Extent{Start: g.Start + offset + n, Len: g.Len - offset - n})
		}
	}
	a.free = rest
	return got, nil
}

// Free 归还区间并合并相邻空闲段。
func (a *Allocator) Free(e Extent) error {
	if e.Len <= 0 || e.Start < 0 || e.Start+e.Len > a.total {
		return model.ErrBadOption
	}
	a.free = append(a.free, e)
	sort.Slice(a.free, func(i, j int) bool { return a.free[i].Start < a.free[j].Start })
	merged := a.free[:0]
	for _, x := range a.free {
		if n := len(merged); n > 0 && merged[n-1].Start+merged[n-1].Len == x.Start {
			merged[n-1].Len += x.Len
			continue
		}
		merged = append(merged, x)
	}
	a.free = merged
	return nil
}
