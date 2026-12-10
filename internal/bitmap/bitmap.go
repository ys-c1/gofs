// Package bitmap 管理块位图。
package bitmap

import "gofs/internal/model"

// Bitmap 是定长位图。
type Bitmap struct {
	bits []uint64
	n    int
	used int
}

// New 建位图。
func New(n int) *Bitmap {
	if n <= 0 {
		n = 1
	}
	return &Bitmap{bits: make([]uint64, (n+63)/64), n: n}
}

// Set 置位。
func (b *Bitmap) Set(i int) error {
	if i < 0 || i >= b.n {
		return model.ErrBadOption
	}
	if b.Get(i) {
		return nil
	}
	b.bits[i/64] |= 1 << uint(i%64)
	b.used++
	return nil
}

// Clear 清位。
func (b *Bitmap) Clear(i int) error {
	if i < 0 || i >= b.n {
		return model.ErrBadOption
	}
	if !b.Get(i) {
		return nil
	}
	b.bits[i/64] &^= 1 << uint(i%64)
	b.used--
	return nil
}

// Get 查询。
func (b *Bitmap) Get(i int) bool {
	if i < 0 || i >= b.n {
		return false
	}
	return b.bits[i/64]&(1<<uint(i%64)) != 0
}

// FindRun 找连续 n 个空闲块。
func (b *Bitmap) FindRun(n int) (int, error) {
	if n <= 0 {
		return 0, model.ErrBadOption
	}
	run := 0
	for i := 0; i < b.n; i++ {
		if b.Get(i) {
			run = 0
			continue
		}
		run++
		if run == n {
			return i - n + 1, nil
		}
	}
	return 0, model.ErrNoSpace
}

// Used 返回已用块数。
func (b *Bitmap) Used() int { return b.used }
