// Package bitmapfault 注入重复分配。
package bitmapfault

// Bitmap 是块位图。
type Bitmap struct {
	bits []bool
}

// New 建位图。
func New(n int) *Bitmap {
	if n <= 0 {
		n = 1
	}
	return &Bitmap{bits: make([]bool, n)}
}

// Set 置位，返回是否发生重复分配。
func (b *Bitmap) Set(i int) (bool, bool) {
	if i < 0 || i >= len(b.bits) {
		return false, false
	}
	if b.bits[i] {
		return true, true
	}
	b.bits[i] = true
	return true, false
}

// DoubleAllocs 统计被重复置位的块数。
func DoubleAllocs(seq []int) int {
	b := New(max(seq) + 1)
	n := 0
	for _, i := range seq {
		ok, dup := b.Set(i)
		if ok && dup {
			n++
		}
	}
	return n
}

func max(xs []int) int {
	m := 0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

// NaiveAlloc 还原“查找与置位分离”的朴素分配器：并发下两个分配者
// 可能先查到同一块、再各自置位，从而重复分配。仅用于故障复现对照。
func NaiveAlloc(b *Bitmap, from, to int) (int, bool) {
	for i := from; i < to; i++ {
		if !b.bits[i] { // 读到空闲（未加锁）
			b.bits[i] = true // 随后置位，两步之间可被抢占
			return i, true
		}
	}
	return 0, false
}
