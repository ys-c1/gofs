// Package extentfault 注入区间重叠与空洞统计错误。
package extentfault

// Extent 是区间。
type Extent struct {
	Start int
	Len   int
}

// Overlaps 返回相互重叠的区间对数。
func Overlaps(es []Extent) int {
	n := 0
	for i := 0; i < len(es); i++ {
		for j := i + 1; j < len(es); j++ {
			if es[i].Start < es[j].Start+es[j].Len && es[j].Start < es[i].Start+es[i].Len {
				n++
			}
		}
	}
	return n
}

// Cover 返回被覆盖的块数（去重）。
func Cover(es []Extent, total int) int {
	hit := make([]bool, total)
	for _, e := range es {
		for i := e.Start; i < e.Start+e.Len && i < total; i++ {
			if i >= 0 {
				hit[i] = true
			}
		}
	}
	n := 0
	for _, h := range hit {
		if h {
			n++
		}
	}
	return n
}

// HoleRatio 返回空洞比例。
func HoleRatio(es []Extent, total int) float64 {
	if total <= 0 {
		return 0
	}
	return 1 - float64(Cover(es, total))/float64(total)
}
