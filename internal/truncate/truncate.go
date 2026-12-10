// Package truncate 处理文件截断与空间回收。
package truncate

import "gofs/internal/model"

// Range 是块区间。
type Range struct {
	Start int
	Len   int
}

// Plan 计算需要释放的区间。
func Plan(oldSize, newSize, blockSize int) ([]Range, error) {
	if blockSize <= 0 || oldSize < 0 || newSize < 0 {
		return nil, model.ErrBadOption
	}
	if newSize >= oldSize {
		return nil, nil
	}
	first := (newSize + blockSize - 1) / blockSize
	last := (oldSize - 1) / blockSize
	if first > last {
		return nil, nil
	}
	return []Range{{Start: first, Len: last - first + 1}}, nil
}

// Freed 返回释放的块数。
func Freed(rs []Range) int {
	n := 0
	for _, r := range rs {
		n += r.Len
	}
	return n
}
