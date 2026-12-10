package truncate

import (
	"bytes"
	"io"
	"testing"

	"gofs/internal/bitmap"
	"gofs/internal/block"
	"gofs/internal/model"
)

// newPatternFile 在稀疏设备上建一个 oldBlocks 块的单区间文件，每块写入确定性模式。
func newPatternFile(t *testing.T, bs, oldBlocks, poolBlocks int) (*File, *BitmapPool, *SparseStore) {
	t.Helper()
	bm := bitmap.New(poolBlocks)
	if _, err := bm.SetRange(0, oldBlocks); err != nil {
		t.Fatal(err)
	}
	pool := NewBitmapPool(bm)
	store := NewSparseStore(bs)
	for lb := 0; lb < oldBlocks; lb++ {
		blk := make([]byte, bs)
		base := int64(lb) * int64(bs)
		for j := range blk {
			blk[j] = PatternByte(base + int64(j))
		}
		if err := store.Write(lb, blk); err != nil {
			t.Fatal(err)
		}
	}
	f, err := NewFile(bs, store, pool, int64(oldBlocks)*int64(bs),
		[]Extent{{Logical: 0, Physical: 0, Blocks: oldBlocks}})
	if err != nil {
		t.Fatal(err)
	}
	return f, pool, store
}

func TestFileAlignedTruncateReadableAndAccounted(t *testing.T) {
	const bs = 4096
	f, pool, store := newPatternFile(t, bs, 8, 32) // 32KiB 文件，池 128KiB
	res, err := f.Truncate(2 * bs)                 // 截到 8KiB，块边界
	if err != nil {
		t.Fatal(err)
	}
	if res.FreedBlocks != 6 || res.KeepBlocks != 2 || res.TailZeroed {
		t.Fatalf("对齐截断结果不对：%+v", res)
	}
	if used := pool.Used(); used != 2 {
		t.Fatalf("位图应只剩 2 块，实得 %d", used)
	}
	// 保留的 8KiB 逐字节与预言机一致。
	got := make([]byte, 2*bs)
	n, err := f.ReadAt(got, 0)
	if err != nil || n != 2*bs {
		t.Fatalf("全量读失败：n=%d err=%v", n, err)
	}
	for off := int64(0); off < 2*bs; off++ {
		if got[off] != PatternByte(off) {
			t.Fatalf("偏移 %d 内容错误", off)
		}
	}
	if _, err := f.ReadAt(make([]byte, 1), 2*bs); err != io.EOF {
		t.Fatalf("边界外应 EOF：%v", err)
	}
	if f.Size() != 2*bs || f.Generation() != 1 {
		t.Fatalf("大小/代次不对：size=%d gen=%d", f.Size(), f.Generation())
	}
	// 用同一设备与最终布局构造新 File（模拟重开），保留内容仍完整可读。
	reopened, err := NewFile(bs, store, pool, 2*bs, f.Layout())
	if err != nil {
		t.Fatalf("重开失败：%v", err)
	}
	probe := make([]byte, 32)
	if _, err := reopened.ReadAt(probe, 2*bs-32); err != nil {
		t.Fatalf("重开后尾部读取失败：%v", err)
	}
	for i, b := range probe {
		if b != PatternByte(2*bs-32+int64(i)) {
			t.Fatal("重开后内容不一致")
		}
	}
}

func TestFileUnalignedTruncateZeroesTail(t *testing.T) {
	const bs = 4096
	f, _, store := newPatternFile(t, bs, 3, 16) // 12KiB
	newSize := int64(bs + 100)                  // 4196：保留块 0、1，块 1 只有前 100 字节有效
	res, err := f.Truncate(newSize)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TailZeroed || res.FreedBlocks != 1 || res.KeepBlocks != 2 {
		t.Fatalf("非对齐截断结果不对：%+v", res)
	}
	blk, err := store.Read(1) // 尾块逻辑 1 == 物理 1
	if err != nil {
		t.Fatal(err)
	}
	for j := 0; j < 100; j++ {
		if blk[j] != PatternByte(int64(bs)+int64(j)) {
			t.Fatalf("尾块有效前缀 %d 被破坏", j)
		}
	}
	for j := 100; j < bs; j++ {
		if blk[j] != 0 {
			t.Fatalf("尾块陈旧字节 %d 未清零", j)
		}
	}
	// 通过文件读路径读有效尾段与文件尾 EOF。
	tail := make([]byte, 100)
	if n, err := f.ReadAt(tail, bs); err != nil || n != 100 {
		t.Fatalf("尾段读失败：n=%d err=%v", n, err)
	}
	for j := 0; j < 100; j++ {
		if tail[j] != PatternByte(int64(bs)+int64(j)) {
			t.Fatalf("尾段内容错 @%d", j)
		}
	}
	if _, err := f.ReadAt(make([]byte, 1), newSize); err != io.EOF {
		t.Fatalf("newSize 处应 EOF：%v", err)
	}
}

func TestFileTruncateToZeroNoopAndGrow(t *testing.T) {
	const bs = 4096
	f, pool, _ := newPatternFile(t, bs, 2, 16)
	res, err := f.Truncate(0)
	if err != nil || res.FreedBlocks != 2 || res.Noop {
		t.Fatalf("截零结果不对：%+v err=%v", res, err)
	}
	if pool.Used() != 0 || f.Size() != 0 {
		t.Fatalf("截零后应无占用：used=%d size=%d", pool.Used(), f.Size())
	}
	if _, err := f.ReadAt(make([]byte, 1), 0); err != io.EOF {
		t.Fatalf("空文件读应 EOF：%v", err)
	}
	// 等长 noop。
	f2, p2, _ := newPatternFile(t, bs, 2, 16)
	r1, err := f2.Truncate(2 * bs)
	if err != nil || !r1.Noop || r1.FreedBlocks != 0 {
		t.Fatalf("等长截断应 noop：%+v %v", r1, err)
	}
	if p2.Used() != 2 {
		t.Fatal("noop 不应改记账")
	}
	// 扩大是稀疏扩展：新区域读零，原内容不变。
	r2, err := f2.Truncate(4 * bs)
	if err != nil || r2.FreedBlocks != 0 {
		t.Fatalf("扩大不应回收：%+v %v", r2, err)
	}
	zeros := make([]byte, bs)
	if n, err := f2.ReadAt(zeros, 2*bs); err != nil || n != bs || !bytes.Equal(zeros, make([]byte, bs)) {
		t.Fatalf("扩展空洞应读零：n=%d err=%v", n, err)
	}
	first := make([]byte, bs)
	if _, err := f2.ReadAt(first, 0); err != nil {
		t.Fatal(err)
	}
	if first[0] != PatternByte(0) {
		t.Fatal("扩大后原前缀内容应不变")
	}
}

func TestFileWriteAtRoundTripAndAllocation(t *testing.T) {
	const bs = 4096
	pool := NewBitmapPool(bitmap.New(64))
	store := NewSparseStore(bs)
	f, err := NewFile(bs, store, pool, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 跨块写入 5000 字节，从偏移 100 开始（覆盖块 0 尾与块 1 头）。
	payload := make([]byte, 5000)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	n, err := f.WriteAt(payload, 100)
	if err != nil || n != 5000 {
		t.Fatalf("WriteAt 失败：n=%d err=%v", n, err)
	}
	if f.Size() != 5100 { // 100+5000
		t.Fatalf("大小应扩展到 5100，实得 %d", f.Size())
	}
	if pool.Used() != 2 {
		t.Fatalf("跨两块应分配 2 块，used=%d", pool.Used())
	}
	got := make([]byte, 5000)
	if _, err := f.ReadAt(got, 100); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("写后读内容不一致")
	}
	// 同块内小改走 RMW，不新增块。
	small := []byte("abc")
	if _, err := f.WriteAt(small, 0); err != nil { // 偏移 0 在块 0，原块 0 前 100 字节为零
		t.Fatal(err)
	}
	if pool.Used() != 2 {
		t.Fatalf("块内写不应分配新块，used=%d", pool.Used())
	}
	head := make([]byte, 3)
	if _, err := f.ReadAt(head, 0); err != nil || string(head) != "abc" {
		t.Fatalf("RMW 写入不对：%q %v", head, err)
	}
	// 负偏移报错。
	if _, err := f.ReadAt(nil, -1); err != model.ErrBadOption {
		t.Fatalf("负偏移应 ErrBadOption：%v", err)
	}
}

// TestFileOverCRCBlockDevice 用仓库自带的带校验 block.Mem 跑截断，
// 证明引擎与既有 block.Device 接口直接兼容。
func TestFileOverCRCBlockDevice(t *testing.T) {
	const bs = 4096
	dev := block.NewMem(16, bs)
	bm := bitmap.New(16)
	if _, err := bm.SetRange(0, 4); err != nil {
		t.Fatal(err)
	}
	pool := NewBitmapPool(bm)
	for lb := 0; lb < 4; lb++ {
		blk := make([]byte, bs)
		for j := range blk {
			blk[j] = PatternByte(int64(lb)*bs + int64(j))
		}
		if err := dev.Write(lb, blk); err != nil {
			t.Fatal(err)
		}
	}
	f, err := NewFile(bs, dev, pool, 4*bs, []Extent{{Logical: 0, Physical: 0, Blocks: 4}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Truncate(bs); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, bs)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("CRC 设备上读保留块失败：%v", err)
	}
	if got[123] != PatternByte(123) {
		t.Fatal("CRC 设备读回内容不对")
	}
	// 对保留块做一次合法覆盖后仍可读；引擎读路径不依赖 SparseStore 特有行为。
	if err := dev.Write(0, bytes.Repeat([]byte("Z"), bs)); err != nil {
		t.Fatal(err)
	}
	z := make([]byte, 1)
	if _, err := f.ReadAt(z, 0); err != nil || z[0] != 'Z' {
		t.Fatalf("覆盖后应读到新内容：%q %v", z, err)
	}
}
