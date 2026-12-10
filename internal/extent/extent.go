// Package extent 管理连续区间的分配与碎片统计。
package extent

import (
	"sort"

	"gofs/internal/model"
)

// Extent 是一段连续块。
type Extent struct {
	Start int
	Len   int
}

// Allocator 是首次适配分配器。
type Allocator struct {
	free []Extent
}

// New 建分配器，totalBlocks 为总块数。
func New(totalBlocks int) *Allocator {
	if totalBlocks <= 0 {
		return &Allocator{}
	}
	return &Allocator{free: []Extent{{Start: 0, Len: totalBlocks}}}
}

// Alloc 分配 n 块，失败返回 ErrNoSpace。
func (a *Allocator) Alloc(n int) (Extent, error) {
	if n <= 0 {
		return Extent{}, model.ErrBadOption
	}
	for i, e := range a.free {
		if e.Len < n {
			continue
		}
		got := Extent{Start: e.Start, Len: n}
		if e.Len == n {
			a.free = append(a.free[:i], a.free[i+1:]...)
		} else {
			a.free[i] = Extent{Start: e.Start + n, Len: e.Len - n}
		}
		return got, nil
	}
	return Extent{}, model.ErrNoSpace
}

// Free 归还区间并合并相邻。
func (a *Allocator) Free(e Extent) error {
	if e.Len <= 0 {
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

// Fragmentation 返回空闲块数除以空闲区间数，越小越碎。
func (a *Allocator) Fragmentation() float64 {
	if len(a.free) == 0 {
		return 0
	}
	total := 0
	for _, e := range a.free {
		total += e.Len
	}
	return float64(total) / float64(len(a.free))
}

// FreeExtents 返回空闲区间副本。
func (a *Allocator) FreeExtents() []Extent { return append([]Extent(nil), a.free...) }
