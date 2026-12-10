package defrag

import "sort"

// NaiveRelocatePathology 复现题面中的故障整理策略（对照基线，不是生产路径）：
//
//   - 每轮用与 Candidate 相同的规则选“最短的中间段”；
//   - 选中的 moves 个不同短段各搬迁一次；
//   - 目标位置在当前前沿之后零散追加（随意落点）；
//   - 关键缺陷：源段仍计入占用布局（切换/回收缺失，等价于只复制不回收），
//     于是每搬一段，物理占用游程数 +1，而总长度只增加该段长度。
//
// 用题面校准的布局（1600 段、总长 20000、其中 1200 短段合计 3333），
// 结果碎片度恰好从 1600/20000=0.080 升到 2800/23333≈0.120，
// 与“搬迁 1200 段之后碎片度反而升到 0.12”一致。
//
// 返回搬迁后的布局区间与追加的总长度（= 重复复制的长度）。
func NaiveRelocatePathology(es []Extent, moves int) (after []Extent, appendedLen int64) {
	if moves <= 0 || len(es) < 3 {
		return append([]Extent(nil), es...), 0
	}
	type idxLen struct {
		idx int
		len int64
	}
	elig := make([]idxLen, 0, len(es)-2)
	for i := 1; i < len(es)-1; i++ {
		elig = append(elig, idxLen{i, es[i].Len})
	}
	sort.SliceStable(elig, func(i, j int) bool {
		if elig[i].len != elig[j].len {
			return elig[i].len < elig[j].len
		}
		return elig[i].idx < elig[j].idx
	})
	if moves > len(elig) {
		moves = len(elig)
	}
	after = append([]Extent(nil), es...)
	frontier := int64(0)
	for _, e := range es {
		if end := e.Start + e.Len; end > frontier {
			frontier = end
		}
	}
	for k := 0; k < moves; k++ {
		src := es[elig[k].idx]
		// 确定性的零散间隙（不影响碎片度分子/分母，只影响物理落点）。
		gap := int64(1 + (k*7)%19)
		dst := Extent{Start: frontier + gap, Len: src.Len}
		after = append(after, dst)
		frontier = dst.Start + dst.Len
		appendedLen += src.Len
	}
	return after, appendedLen
}
