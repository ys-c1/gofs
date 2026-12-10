package bitmap

import (
	"math/bits"

	"gofs/internal/model"
)

// Size 返回位图总位数。
func (b *Bitmap) Size() int { return b.n }

// SetRange 把 [start, start+n) 区间全部置位，返回其中原本为 0、本次新置位的位数。
// 按 64 位字批量操作，供截断/分配的区间级快速路径使用，避免逐位调用 Set。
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
		var delta int
		if bit == 0 && span == 64 {
			old := b.bits[word]
			delta = 64 - bits.OnesCount64(old)
			b.bits[word] = ^uint64(0)
		} else {
			var mask uint64
			for k := 0; k < span; k++ {
				mask |= 1 << uint(bit+k)
			}
			old := b.bits[word]
			delta = int(bits.OnesCount64(mask &^ old))
			b.bits[word] |= mask
		}
		changed += delta
		b.used += delta
		i += span
	}
	return changed, nil
}

// ClearRange 把 [start, start+n) 区间全部清位，返回其中原本为 1、本次实际释放的位数。
// 截断回收走这个批量入口：8GB/4K 的文件有两百万块，逐块 Clear 会把时间花在
// 两百万次位图调用上，批量清字只需要约三万次字操作。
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
		var delta int
		if bit == 0 && span == 64 {
			old := b.bits[word]
			delta = bits.OnesCount64(old)
			b.bits[word] = 0
		} else {
			var mask uint64
			for k := 0; k < span; k++ {
				mask |= 1 << uint(bit+k)
			}
			old := b.bits[word]
			delta = int(bits.OnesCount64(mask & old))
			b.bits[word] &^= mask
		}
		changed += delta
		b.used -= delta
		i += span
	}
	if b.used < 0 {
		b.used = 0
	}
	return changed, nil
}
