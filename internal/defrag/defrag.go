// Package defrag 做在线碎片整理决策。
package defrag

// Extent 是占用区间。
type Extent struct {
	Start int64
	Len   int64
}

// Fragmentation 返回碎片度：区间数除以总块数。
func Fragmentation(es []Extent) float64 {
	var total int64
	for _, e := range es {
		total += e.Len
	}
	if total == 0 {
		return 0
	}
	return float64(len(es)) / float64(total)
}

// Candidate 返回可搬迁区间：长度小于阈值且不在首尾。
func Candidate(es []Extent, minLen int64) (int, bool) {
	if minLen <= 0 || len(es) < 3 {
		return 0, false
	}
	best := -1
	for i := 1; i < len(es)-1; i++ {
		if es[i].Len >= minLen {
			continue
		}
		if best < 0 || es[i].Len < es[best].Len {
			best = i
		}
	}
	return best, best >= 0
}

// Moved 计算搬迁后可减少的区间数。
func Moved(es []Extent, idx int) int {
	if idx <= 0 || idx >= len(es)-1 {
		return 0
	}
	return 1
}
