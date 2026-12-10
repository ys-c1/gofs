// Package extentmap 维护逻辑块到物理块的映射。
package extentmap

import "gofs/internal/model"

// Map 是稀疏映射，-1 表示空洞。
type Map struct {
	m map[int]int
}

// New 建映射。
func New() *Map { return &Map{m: map[int]int{}} }

// Set 建立映射。
func (x *Map) Set(logical, physical int) error {
	if logical < 0 || physical < -1 {
		return model.ErrBadOption
	}
	if physical == -1 {
		delete(x.m, logical)
		return nil
	}
	x.m[logical] = physical
	return nil
}

// Get 查询物理块。
func (x *Map) Get(logical int) (int, bool) {
	p, ok := x.m[logical]
	return p, ok
}

// Holes 统计区间内空洞数。
func (x *Map) Holes(from, to int) int {
	if to <= from {
		return 0
	}
	n := 0
	for i := from; i < to; i++ {
		if _, ok := x.m[i]; !ok {
			n++
		}
	}
	return n
}
