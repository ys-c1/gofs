// Package bitmap 管理块位图。
//
// 存储：每块 1 位，按 64 位字打包；位图常驻字节数约为块数的 1/8，
// 另加逐级“整组已满”汇总位（约 1/512），总开销约 0.127 字节/块。
//
// 查找：维护多级汇总位图，某组数据字全部占满时整组跳过（一次跳 64 个
// 字），因此查找耗时与位图规模只是对数相关，不再逐块扫描。
//
// 并发：Allocate 在同一临界区内完成“查找 + 置位 + 计数”，并发分配
// 同一段空闲区不会拿到同一个块；FreeRange 同样原子。FindRun 只读，
// 与随后的 Set 分两步调用不具备原子性，需要分配请直接使用 Allocate。
package bitmap

import (
	"math/bits"
	"sync"

	"gofs/internal/model"
)

// Bitmap 是定长位图。
type Bitmap struct {
	mu sync.Mutex
	// bits 每块 1 位；末尾字的越界位恒为 0（视为已占用）。
	bits []uint64
	// levels[0] 每个字一位：1 表示该数据字已全部占用；
	// levels[1] 每个 levels[0] 字一位：1 表示该组的 64 个字全部已满；
	// 依此类推，直到最高层只剩一个字。每层末尾不足 64 位的补位恒为 1。
	levels [][]uint64
	// hint 是下次查找的起始字，分配后前移，释放时回退，避免每次从头扫。
	hint int
	n    int
	used int
}

// New 建位图。
func New(n int) *Bitmap {
	if n <= 0 {
		n = 1
	}
	words := (n + 63) / 64
	b := &Bitmap{n: n, bits: make([]uint64, words)}
	// levels[0] 与数据字一一对应，其后每层为上一层字数的 1/64。
	lv := make([]uint64, (words+63)/64)
	b.levels = [][]uint64{lv}
	for last := lv; len(last) > 1; {
		next := make([]uint64, (len(last)+63)/64)
		b.levels = append(b.levels, next)
		last = next
	}
	b.fillLevelPadding()
	return b
}

// fillLevelPadding 把每层末尾不足 64 位的补位置 1，使“整组已满”判定
// 只需比较字是否全 1。
func (b *Bitmap) fillLevelPadding() {
	for k, lv := range b.levels {
		var children int
		if k == 0 {
			children = len(b.bits)
		} else {
			children = len(b.levels[k-1])
		}
		pad := children % 64
		if pad == 0 {
			continue
		}
		lv[len(lv)-1] |= ^uint64(0) << uint(pad)
	}
}

// validMask 返回第 w 个字中合法块对应的掩码；末字的越界位不合法。
func (b *Bitmap) validMask(w int) uint64 {
	if w != len(b.bits)-1 {
		return ^uint64(0)
	}
	if r := b.n % 64; r != 0 {
		return (uint64(1) << uint(r)) - 1
	}
	return ^uint64(0)
}

// refreshWord 按数据字内容重算其满标志并逐级向上传播。
// 调用方必须持锁。
func (b *Bitmap) refreshWord(w int) {
	word := b.bits[w]
	isFull := word&b.validMask(w) == b.validMask(w)
	var want uint64
	if isFull {
		want = 1
	}
	idx := w
	for k := 0; ; k++ {
		cur := b.levels[k][idx/64]>>uint(idx%64)&1 != 0
		if cur == (want != 0) {
			return // 本层及更高层都不会变化
		}
		if want != 0 {
			b.levels[k][idx/64] |= 1 << uint(idx%64)
		} else {
			b.levels[k][idx/64] &^= 1 << uint(idx%64)
		}
		if k+1 >= len(b.levels) {
			return
		}
		group := idx / 64
		want = 0
		if b.levels[k][group] == ^uint64(0) {
			want = 1
		}
		idx = group
	}
}

// getLocked 查询，调用方必须持锁。
func (b *Bitmap) getLocked(i int) bool {
	return b.bits[i/64]&(1<<uint(i%64)) != 0
}

// setLocked 置位，调用方必须持锁。
func (b *Bitmap) setLocked(i int) {
	if b.getLocked(i) {
		return
	}
	w := i / 64
	b.bits[w] |= 1 << uint(i%64)
	b.used++
	b.refreshWord(w)
	if w < b.hint {
		b.hint = w
	}
}

// clearLocked 清位，调用方必须持锁。
func (b *Bitmap) clearLocked(i int) {
	if !b.getLocked(i) {
		return
	}
	w := i / 64
	b.bits[w] &^= 1 << uint(i%64)
	b.used--
	b.refreshWord(w)
	if w < b.hint {
		b.hint = w
	}
}

// Set 置位。
func (b *Bitmap) Set(i int) error {
	if i < 0 || i >= b.n {
		return model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setLocked(i)
	return nil
}

// Clear 清位。
func (b *Bitmap) Clear(i int) error {
	if i < 0 || i >= b.n {
		return model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clearLocked(i)
	return nil
}

// MarkRange 原子地占用 [start, start+n) 的块（用于初始化布局）。
func (b *Bitmap) MarkRange(start, n int) error {
	if start < 0 || n <= 0 || start+n > b.n {
		return model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := start; i < start+n; i++ {
		b.setLocked(i)
	}
	return nil
}

// FreeRange 原子地释放 [start, start+n) 的块。
func (b *Bitmap) FreeRange(start, n int) error {
	if start < 0 || n <= 0 || start+n > b.n {
		return model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := start; i < start+n; i++ {
		b.clearLocked(i)
	}
	return nil
}

// Get 查询。
func (b *Bitmap) Get(i int) bool {
	if i < 0 || i >= b.n {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.getLocked(i)
}

// Used 返回已用块数。
func (b *Bitmap) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Free 返回空闲块数。
func (b *Bitmap) Free() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n - b.used
}

// Bytes 返回位图常驻存储字节数（数据位 + 各级汇总位），不含结构体本身。
func (b *Bitmap) Bytes() int {
	n := len(b.bits)
	for _, lv := range b.levels {
		n += len(lv)
	}
	return n * 8
}

// Allocate 原子地找到并占用连续 n 个空闲块，返回起始块号。
//
// 查找与置位在同一临界区内完成，并发调用不会重复分配同一块；
// 找不到时返回 model.ErrNoSpace，且不改变位图。
func (b *Bitmap) Allocate(n int) (int, error) {
	if n <= 0 {
		return 0, model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.n || b.n-b.used < n {
		return 0, model.ErrNoSpace
	}
	start, ok := b.findRunLocked(n)
	if !ok {
		return 0, model.ErrNoSpace
	}
	for i := start; i < start+n; i++ {
		b.bits[i/64] |= 1 << uint(i%64)
	}
	b.used += n
	for w := start / 64; w <= (start+n-1)/64; w++ {
		b.refreshWord(w)
	}
	b.hint = start / 64
	return start, nil
}

// FindRun 找连续 n 个空闲块，返回起始块号，但不占用。
//
// 结果只是瞬时快照；需要真正分配请用 Allocate，否则
// “FindRun 后再 Set”的写法在并发下会重复分配同一块。
func (b *Bitmap) FindRun(n int) (int, error) {
	if n <= 0 {
		return 0, model.ErrBadOption
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.n || b.n-b.used < n {
		return 0, model.ErrNoSpace
	}
	start, ok := b.findRunLocked(n)
	if !ok {
		return 0, model.ErrNoSpace
	}
	return start, nil
}

// findRunLocked 从 hint 起按“首次适配 + 回绕”找连续 n 个空闲块。
// 调用方必须持锁并已确认空闲块数足够。
func (b *Bitmap) findRunLocked(n int) (int, bool) {
	words := len(b.bits)
	hint := b.hint
	if hint < 0 || hint >= words {
		hint = 0
	}
	if start, ok := b.findRunIn(n, hint, words); ok {
		return start, true
	}
	if hint > 0 {
		return b.findRunIn(n, 0, hint)
	}
	return 0, false
}

// findRunIn 在字区间 [lo, hi) 内找连续 n 个空闲块。
func (b *Bitmap) findRunIn(n, lo, hi int) (int, bool) {
	for lo < hi {
		w := b.firstNonFull(lo)
		if w < 0 || w >= hi {
			return 0, false
		}
		// 只在这个未满的字里枚举空闲起点，再向右数连续空闲长度。
		free := ^b.bits[w] & b.validMask(w)
		base := w * 64
		for free != 0 {
			off := bits.TrailingZeros64(free)
			start := base + off
			free &^= uint64(1) << uint(off)
			if start+n > b.n {
				return 0, false // 更靠后的起点只会更越界
			}
			if b.freeRunFrom(start, n) >= n {
				return start, true
			}
		}
		lo = w + 1
	}
	return 0, false
}

// firstNonFull 返回下标 >= from 的第一个未满数据字，找不到返回 -1。
// 借助多级汇总位图一次跳过 64 个字（乃至 64×64 个字）。
func (b *Bitmap) firstNonFull(from int) int {
	return b.firstZero(0, from)
}

// firstZero 在第 level 层汇总位图中找下标 >= from 的第一个 0 位。
// 0 表示“该组未满”或“该数据字未满”。找不到返回 -1。
func (b *Bitmap) firstZero(level, from int) int {
	if from < 0 {
		from = 0
	}
	lv := b.levels[level]
	w := from / 64
	if w >= len(lv) {
		return -1
	}
	m := ^lv[w] & (^uint64(0) << uint(from%64))
	if m != 0 {
		return w*64 + bits.TrailingZeros64(m)
	}
	if w+1 >= len(lv) {
		return -1
	}
	if level+1 < len(b.levels) {
		j := b.firstZero(level+1, w+1)
		if j < 0 {
			return -1
		}
		if j >= len(lv) {
			return -1
		}
		return j*64 + bits.TrailingZeros64(^lv[j])
	}
	// 最高层：逐字扫描到末尾。
	for j := w + 1; j < len(lv); j++ {
		if z := ^lv[j]; z != 0 {
			return j*64 + bits.TrailingZeros64(z)
		}
	}
	return -1
}

// freeRunFrom 返回从 start 起连续空闲的块数，最多数到 max（够用即停）。
func (b *Bitmap) freeRunFrom(start, max int) int {
	w := start / 64
	off := start % 64
	got := 0
	for w < len(b.bits) && got < max {
		shifted := ^b.bits[w] >> uint(off)
		if w == len(b.bits)-1 {
			shifted &= b.validMask(w) >> uint(off)
		}
		l := bits.TrailingZeros64(^shifted)
		if l > 64-off {
			l = 64 - off // 数不到字内实存位之外
		}
		got += l
		if l < 64-off {
			break // 字内遇到已占用块，连续段到此为止
		}
		off = 0
		w++
	}
	if got > max {
		got = max
	}
	return got
}
