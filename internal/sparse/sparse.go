// Package sparse 计算空洞文件的实际占用。
package sparse

// Extent 是已写区间。
type Extent struct {
	Start int64
	Len   int64
}

// Used 返回去重后的实际占用字节。
func Used(es []Extent) int64 {
	if len(es) == 0 {
		return 0
	}
	sorted := append([]Extent(nil), es...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].Start < sorted[j-1].Start; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	var total int64
	curStart, curEnd := sorted[0].Start, sorted[0].Start+sorted[0].Len
	for _, e := range sorted[1:] {
		if e.Start > curEnd {
			total += curEnd - curStart
			curStart, curEnd = e.Start, e.Start+e.Len
			continue
		}
		if end := e.Start + e.Len; end > curEnd {
			curEnd = end
		}
	}
	return total + curEnd - curStart
}

// Sparsity 返回空洞比例：1 - 占用/逻辑大小。
func Sparsity(size, used int64) float64 {
	if size <= 0 {
		return 0
	}
	if used > size {
		used = size
	}
	return 1 - float64(used)/float64(size)
}
