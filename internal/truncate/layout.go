package truncate

import (
	"sort"

	"gofs/internal/model"
)

// Extent 把一段连续逻辑块映射到一段连续物理块。
//
// Logical 是文件内逻辑块号（字节偏移 / BlockSize）；Physical 是块设备上的
// 物理块号；Blocks 是连续块数。同一文件的 Extent 按 Logical 升序、逻辑区间
// 互不重叠；物理区间也互不重叠（碎片化布局下物理顺序不必与逻辑顺序一致）。
type Extent struct {
	Logical  int
	Physical int
	Blocks   int
}

// LogicalEnd 返回逻辑块区间右端（不含）。
func (e Extent) LogicalEnd() int { return e.Logical + e.Blocks }

// BlocksForSize 返回大小 size 覆盖的逻辑块数：尾块不足一块也占一个块。
// size 为 0 时返回 0。
func BlocksForSize(size int64, blockSize int) int {
	if size <= 0 || blockSize <= 0 {
		return 0
	}
	return int((size + int64(blockSize) - 1) / int64(blockSize))
}

// CutResult 是一次截断的区间切分结果。
type CutResult struct {
	// Keep 是截断后保留的区间（新切片，可直接发布）。
	Keep []Extent
	// Drop 是被删掉、物理块需要归还的区间。
	Drop []Extent
	// KeepBlocks 是保留的逻辑块数，等于 ceil(newSize/blockSize)。
	KeepBlocks int
	// TailBlock 是含新文件尾有效字节的最后一个逻辑块号；
	// 新大小恰好按块对齐或 newSize==0 时为 -1。
	TailBlock int
	// TailLen 是尾块内的有效字节数（newSize % blockSize）；对齐时为 0。
	TailLen int
}

// CutLayout 计算把文件从 oldSize 缩小到 newSize 后的区间布局与待释放区间。
//
// 切分规则：逻辑区间完全落在切点之前的 Extent 整块保留；完全落在切点之后的
// 整块丢弃；跨过切点的 Extent 拆成“保留前缀 + 丢弃后缀”，丢弃后缀的物理起点
// 随保留块数同步后移。这样块边界上的截断只产生整版块的保留/释放，绝不会把
// 一个映射拆成读不出来的半块；非块对齐的截断保留含尾字节的那个完整块，
// 由 File 负责把尾块中 newSize 之后的陈旧字节清零。
//
// 只接受严格缩小（newSize < oldSize）；等长与扩大由 File.Truncate 走单独路径。
func CutLayout(es []Extent, oldSize, newSize int64, blockSize int) (CutResult, error) {
	if blockSize <= 0 || oldSize < 0 || newSize < 0 {
		return CutResult{}, model.ErrBadOption
	}
	if newSize >= oldSize {
		return CutResult{}, model.ErrBadOption
	}
	keepBlocks := BlocksForSize(newSize, blockSize)
	tailLen := int(newSize % int64(blockSize))
	tailBlock := -1
	if tailLen > 0 {
		tailBlock = keepBlocks - 1
	}
	out := CutResult{KeepBlocks: keepBlocks, TailBlock: tailBlock, TailLen: tailLen}
	for _, e := range es {
		le, re := e.Logical, e.Logical+e.Blocks
		switch {
		case re <= keepBlocks:
			// 整块都在保留侧（含右端恰好等于切点的对齐情形）。
			out.Keep = append(out.Keep, e)
		case le >= keepBlocks:
			// 整块都在删除侧。
			out.Drop = append(out.Drop, e)
		default:
			// 跨切点：[le, keepBlocks) 保留，[keepBlocks, re) 释放。
			keepN := keepBlocks - le
			dropN := re - keepBlocks
			if keepN > 0 {
				out.Keep = append(out.Keep, Extent{
					Logical:  le,
					Physical: e.Physical,
					Blocks:   keepN,
				})
			}
			if dropN > 0 {
				out.Drop = append(out.Drop, Extent{
					Logical:  keepBlocks,
					Physical: e.Physical + keepN,
					Blocks:   dropN,
				})
			}
		}
	}
	return out, nil
}

// ValidateLayout 校验初始/重开的区间布局：参数为正、逻辑区间有序不重叠且
// 不超出 size 覆盖的块范围、物理区间互不重叠。返回排序后的副本。
func ValidateLayout(es []Extent, size int64, blockSize int) ([]Extent, error) {
	if blockSize <= 0 || size < 0 {
		return nil, model.ErrBadOption
	}
	keepBlocks := BlocksForSize(size, blockSize)
	cp := append([]Extent(nil), es...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Logical < cp[j].Logical })
	for i, e := range cp {
		if e.Logical < 0 || e.Physical < 0 || e.Blocks <= 0 {
			return nil, model.ErrBadOption
		}
		if e.Logical+e.Blocks > keepBlocks {
			return nil, model.ErrBadOption
		}
		if i > 0 && e.Logical < cp[i-1].Logical+cp[i-1].Blocks {
			return nil, model.ErrBadOption // 逻辑区间重叠或乱序
		}
	}
	phys := append([]Extent(nil), cp...)
	sort.Slice(phys, func(i, j int) bool { return phys[i].Physical < phys[j].Physical })
	for i := 1; i < len(phys); i++ {
		if phys[i].Physical < phys[i-1].Physical+phys[i-1].Blocks {
			return nil, model.ErrBadOption // 物理区间重叠
		}
	}
	return cp, nil
}

// FindExtent 在按 Logical 升序且互不重叠的布局里查找覆盖逻辑块 lb 的区间。
func FindExtent(es []Extent, lb int) (Extent, bool) {
	i := sort.Search(len(es), func(i int) bool {
		return es[i].Logical+es[i].Blocks > lb
	})
	if i < len(es) && es[i].Logical <= lb && lb < es[i].Logical+es[i].Blocks {
		return es[i], true
	}
	return Extent{}, false
}

// Coalesce 合并相邻区间：逻辑块首尾相接且物理块也首尾相接时合并为一个区间，
// 保持“一段连续逻辑映射一段连续物理”的紧凑表示。
func Coalesce(es []Extent) []Extent {
	if len(es) == 0 {
		return nil
	}
	sorted := append([]Extent(nil), es...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Logical < sorted[j].Logical })
	out := sorted[:0]
	for _, e := range sorted {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.Logical+last.Blocks == e.Logical && last.Physical+last.Blocks == e.Physical {
				last.Blocks += e.Blocks
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// PatternByte 是验收用的确定性内容预言机：同一文件偏移永远得到同一字节，
// 且字节随偏移充分变化，能发现错块、串块与陈旧尾部。
func PatternByte(off int64) byte {
	x := uint64(off) + 0x9e3779b97f4a7c15
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return byte(x)
}
