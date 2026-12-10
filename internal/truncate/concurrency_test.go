package truncate

import (
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"

	"gofs/internal/bitmap"
)

// readPrefixBlocks 让读者反复读取 [0,target) 内的随机完整块并校验内容预言机。
// 返回校验次数与失败数（原子计数）。
func readPrefixBlocks(t *testing.T, f *File, keepBlocks, bs, samples int, seed int64, checks, failures *atomic.Int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	buf := make([]byte, bs)
	for s := 0; s < samples; s++ {
		lb := rng.Intn(keepBlocks)
		off := int64(lb) * int64(bs)
		n, err := f.ReadAt(buf, off)
		checks.Add(1)
		if err != nil || n != bs {
			failures.Add(1)
			continue
		}
		for j := 0; j < bs; j++ {
			if buf[j] != PatternByte(off+int64(j)) {
				failures.Add(1)
				break
			}
		}
	}
}

// TestConcurrentSameTargetTruncateAndReaders：同一文件被 8 个截断者同时截到
// 1MB，另有 16 个读者持续读保留前缀。所有截断串行化后恰好一次真正回收，
// 总回收块数精确；读者零失败；最终记账一致。
func TestConcurrentSameTargetTruncateAndReaders(t *testing.T) {
	const bs = 4096
	const oldBlocks = 16384 // 64MiB
	const target = HeadlineNewBytes
	keep := BlocksForSize(target, bs)

	pool := NewBitmapPool(bitmap.New(oldBlocks + 64))
	bm := pool.Bitmap()
	if _, err := bm.SetRange(0, oldBlocks); err != nil {
		t.Fatal(err)
	}
	store := NewSparseStore(bs)
	for lb := 0; lb < keep; lb++ {
		blk := make([]byte, bs)
		baseOff := int64(lb) * int64(bs)
		for j := range blk {
			blk[j] = PatternByte(baseOff + int64(j))
		}
		if err := store.Write(lb, blk); err != nil {
			t.Fatal(err)
		}
	}
	f, err := NewFile(bs, store, pool, int64(oldBlocks)*bs,
		[]Extent{{Logical: 0, Physical: 0, Blocks: oldBlocks}})
	if err != nil {
		t.Fatal(err)
	}

	var checks, failures, mismatch atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for r := 0; r < 16; r++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			<-start
			readPrefixBlocks(t, f, keep, bs, 250, seed, &checks, &failures)
		}(int64(r) + 1)
	}

	var resMu sync.Mutex
	var freedSum int
	noopCount := 0
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := f.Truncate(target)
			if err != nil {
				mismatch.Add(1)
				return
			}
			resMu.Lock()
			freedSum += res.FreedBlocks
			if res.Noop {
				noopCount++
			}
			resMu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if failures.Load() != 0 {
		t.Fatalf("并发读出现 %d 次内容/读取失败（共校验 %d 次）", failures.Load(), checks.Load())
	}
	if mismatch.Load() != 0 {
		t.Fatal("截断调用返回错误")
	}
	if freedSum != oldBlocks-keep {
		t.Fatalf("8 个并发同目标截断的回收块合计应为 %d，实得 %d（noop=%d）",
			oldBlocks-keep, freedSum, noopCount)
	}
	if noopCount != 7 {
		t.Fatalf("应恰好 7 个空操作截断，实得 %d", noopCount)
	}
	size, mapped, used := f.Accounting()
	if size != target || mapped != keep || used != keep {
		t.Fatalf("最终记账不一致：size=%d mapped=%d poolUsed=%d（期望 %d/%d/%d）",
			size, mapped, used, target, keep, keep)
	}
}

// TestConcurrentMultiFileTruncateAccounting：32 个文件共享一个块池，
// 每文件 16MiB，各自并发截断到 1MiB 并伴随读者；之后全部再截一次同目标。
// 位图计数必须恰好等于 32*256，任何重复回收/丢失回收都会让 Used 偏离。
func TestConcurrentMultiFileTruncateAccounting(t *testing.T) {
	const bs = 4096
	const files = 32
	const oldBlocks = 4096 // 16MiB/文件
	const target = HeadlineNewBytes
	keep := BlocksForSize(target, bs)

	pool := NewBitmapPool(bitmap.New(files*oldBlocks + 256))
	bm := pool.Bitmap()
	store := NewSparseStore(bs)
	fs := make([]*File, files)
	for i := 0; i < files; i++ {
		base := i * oldBlocks
		if _, err := bm.SetRange(base, oldBlocks); err != nil {
			t.Fatal(err)
		}
		for lb := 0; lb < keep; lb++ {
			blk := make([]byte, bs)
			baseOff := int64(lb) * int64(bs)
			for j := range blk {
				blk[j] = PatternByte(baseOff + int64(j))
			}
			if err := store.Write(base+lb, blk); err != nil {
				t.Fatal(err)
			}
		}
		f, err := NewFile(bs, store, pool, int64(oldBlocks)*bs,
			[]Extent{{Logical: 0, Physical: base, Blocks: oldBlocks}})
		if err != nil {
			t.Fatal(err)
		}
		fs[i] = f
	}

	var checks, failures, mismatch atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, f := range fs {
		wg.Add(1)
		go func(idx int, f *File) {
			defer wg.Done()
			<-start
			res, err := f.Truncate(target)
			if err != nil || res.FreedBlocks != oldBlocks-keep {
				mismatch.Add(1)
				return
			}
		}(i, f)
		for r := 0; r < 2; r++ {
			wg.Add(1)
			go func(f *File, seed int64) {
				defer wg.Done()
				<-start
				readPrefixBlocks(t, f, keep, bs, 100, seed, &checks, &failures)
			}(f, int64(i)*100003+int64(r)*97+1)
		}
	}
	close(start)
	wg.Wait()

	if failures.Load() != 0 {
		t.Fatalf("多文件并发读失败 %d 次（校验 %d）", failures.Load(), checks.Load())
	}
	if mismatch.Load() != 0 {
		t.Fatal("存在截断回收块数不符的文件")
	}
	if used := pool.Used(); used != files*keep {
		t.Fatalf("首轮后池已用 %d，期望 %d", used, files*keep)
	}

	// 第二轮：全部文件同目标再截一次，必须全部 noop，计数不变。
	var wg2 sync.WaitGroup
	for _, f := range fs {
		wg2.Add(1)
		go func(f *File) {
			defer wg2.Done()
			res, err := f.Truncate(target)
			if err != nil || !res.Noop || res.FreedBlocks != 0 {
				mismatch.Add(1)
			}
		}(f)
	}
	wg2.Wait()
	if mismatch.Load() != 0 {
		t.Fatal("第二轮重复截断出现非 noop 或错误")
	}
	if used := pool.Used(); used != files*keep {
		t.Fatalf("第二轮后池已用 %d，期望仍为 %d（不得重复回收）", used, files*keep)
	}
	for i, f := range fs {
		size, mapped, _ := f.Accounting()
		if size != target || mapped != keep {
			t.Fatalf("文件 %d 最终布局不对：size=%d mapped=%d", i, size, mapped)
		}
	}
}

// TestConcurrentTruncateLadderPerFile：每个文件独立走 32MiB→16MiB→4MiB→1MiB
// 的串行缩小阶梯，同时有读者持续读保留前缀；阶梯每一步都精确回收，最终共享池
// 计数等于所有文件保留块之和。
func TestConcurrentTruncateLadderPerFile(t *testing.T) {
	const bs = 4096
	const files = 8
	const startBlocks = 8192 // 32MiB
	ladder := []int64{16 << 20, 4 << 20, HeadlineNewBytes}

	pool := NewBitmapPool(bitmap.New(files*startBlocks + 256))
	bm := pool.Bitmap()
	store := NewSparseStore(bs)
	fs := make([]*File, files)
	for i := 0; i < files; i++ {
		base := i * startBlocks
		if _, err := bm.SetRange(base, startBlocks); err != nil {
			t.Fatal(err)
		}
		for lb := 0; lb < 256; lb++ { // 最终 1MiB 前缀
			blk := make([]byte, bs)
			baseOff := int64(lb) * int64(bs)
			for j := range blk {
				blk[j] = PatternByte(baseOff + int64(j))
			}
			if err := store.Write(base+lb, blk); err != nil {
				t.Fatal(err)
			}
		}
		f, err := NewFile(bs, store, pool, int64(startBlocks)*bs,
			[]Extent{{Logical: 0, Physical: base, Blocks: startBlocks}})
		if err != nil {
			t.Fatal(err)
		}
		fs[i] = f
	}

	var checks, failures, mismatch atomic.Int64
	var wg sync.WaitGroup
	for i, f := range fs {
		wg.Add(1)
		go func(idx int, f *File) {
			defer wg.Done()
			prev := int64(startBlocks) * bs
			for _, target := range ladder {
				res, err := f.Truncate(target)
				if err != nil {
					mismatch.Add(1)
					return
				}
				wantFreed := BlocksForSize(prev, bs) - BlocksForSize(target, bs)
				if res.FreedBlocks != wantFreed {
					mismatch.Add(1)
					return
				}
				prev = target
			}
		}(i, f)
		for r := 0; r < 2; r++ {
			wg.Add(1)
			seed := int64(i)*777 + int64(r) + 1
			go func(f *File, seed int64) {
				defer wg.Done()
				readPrefixBlocks(t, f, 256, bs, 200, seed, &checks, &failures)
			}(f, seed)
		}
	}
	wg.Wait()

	if failures.Load() != 0 {
		t.Fatalf("阶梯并发读失败 %d（校验 %d）", failures.Load(), checks.Load())
	}
	if mismatch.Load() != 0 {
		t.Fatal("阶梯截断回收计数有误")
	}
	if used := pool.Used(); used != files*256 {
		t.Fatalf("阶梯结束池已用 %d，期望 %d", used, files*256)
	}
}
