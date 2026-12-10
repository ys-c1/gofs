package bitmap

import (
	"math/bits"

	"gofs/internal/model"
)

// Size 返回位图总位数。
func (b *Bitmap) Size() int { return b.n }

// SetRange 把 [start, start+n) 全部置位，返回其中原本为 0、本次新置位的位数。
// 按 64 位字批量操作，避免对 8GB 文件的 195 万块逐位调用 Set。
func (b *Bitmap) SetRange(start, n int) (int, error) {
	if start < 0 || n <= 0 || start+n > b.n {
		return 0, model.ErrBadOption
	}
	changed := 0
	for i := start; i < start+n; {
		word := i / 64
		bit := i % 64
		span := 64 - bit
		if rem := start + n - i; rem < span {
			span = rem
		}
		old := b.bits[word]
		var mask uint64
		if bit == 0 && span == 64 {
			mask = ^uint64(0)
		} else {
			for k := 0; k < span; k++ {
				mask |= 1 << uint(bit+k)
			}
		}
		delta := int(bits.OnesCount64(mask &^ old))
		b.bits[word] = old | mask
		changed += delta
		b.used += delta
		i += span
	}
	return changed, nil
}

// ClearRange 把 [start, start+n) 全部清位，返回其中原本为 1、本次实际释放的位数。
// 回收计数以这里的返回值为准：并发或重复归还同一区间时，第二次数到 0，
// 不会把已用块数减成负数。
func (b *Bitmap) ClearRange(start, n int) (int, error) {
	if start < 0 || n <= 0 || start+n > b.n {
		return 0, model.ErrBadOption
	}
	changed := 0
	for i := start; i < start+n; {
		word := i / 64
		bit := i % 64
		span := 64 - bit
		if rem := start + n - i; rem < span {
			span = rem
		}
		old := b.bits[word]
		var mask uint64
		if bit == 0 && span == 64 {
			mask = ^uint64(0)
		} else {
			for k := 0; k < span; k++ {
				mask |= 1 << uint(bit+k)
			}
		}
		delta := int(bits.OnesCount64(mask & old))
		b.bits[word] = old &^ mask
		changed += delta
		b.used -= delta
		i += span
	}
	if b.used < 0 {
		b.used = 0
	}
	return changed, nil
}
