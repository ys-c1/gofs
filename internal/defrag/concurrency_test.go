package defrag

import (
	"context"
	"hash/crc32"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowMover 在每次搬迁前后注入真实延迟，放大整理窗口，
// 保证并发读者确实与搬迁/映射切换重叠（而不是整理快到读者赶不上）。
type slowMover struct {
	inner Mover
	delay time.Duration
}

func (m *slowMover) Relocate(ctx context.Context, seg *Segment, src, dst Extent, q int64, yield func() error) (int64, uint32, error) {
	if m.delay > 0 {
		t := time.NewTimer(m.delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return 0, 0, ctx.Err()
		case <-t.C:
		}
	}
	return m.inner.Relocate(ctx, seg, src, dst, q, yield)
}

// newLiveStore 构造一个真实字节数据面的小场景：
// 64 个 64KiB 段，段间 40 单位（40*4KiB=160KiB）空洞，
// 初始碎片度 64/512=0.125；数据是每段确定性内容并带 CRC。
func newLiveStore(t *testing.T, mover Mover) (*Engine, *MemDataPlane, map[int64]uint32, int64) {
	t.Helper()
	const unit int64 = 4096
	const nSeg = 64
	const blocks int64 = 16 // 每段 64KiB
	const stride int64 = 48 // 起点步长（Len=16，间隙 32 单位）
	const totalUnits int64 = 4096

	plane := NewMemDataPlane(64 << 20)
	dir := NewDirectory()
	locs := make([]Extent, nSeg)
	sums := make(map[int64]uint32, nSeg)
	segBytes := blocks * unit

	for i := int64(0); i < nSeg; i++ {
		start := i * stride
		loc := Extent{Start: start, Len: blocks}
		locs[i] = loc
		content := make([]byte, segBytes)
		for j := range content {
			content[j] = byte((i*31 + int64(j)*7) & 0xff)
		}
		if n, err := plane.WriteAt(start*unit, content); err != nil || int64(n) != segBytes {
			t.Fatalf("写入种子内容失败 seg=%d n=%d err=%v", i, n, err)
		}
		sum := crc32.ChecksumIEEE(content)
		sums[i] = sum
		if err := dir.Add(&Segment{ID: i, Loc: loc, Live: blocks, Sum: sum, State: SegActive}); err != nil {
			t.Fatal(err)
		}
	}
	alloc := NewAllocator(totalUnits, locs)
	if mover == nil {
		mover = NewByteMover(plane, unit, 1<<20)
	}
	eng := NewEngine(dir, alloc, Config{
		UnitBytes: unit, StartDegree: 0.08, StopDegree: 0.045,
		BudgetBytes: 20 << 30, PackUnits: 128, QuantumBytes: 1 << 20,
		Mover: mover, Plane: plane,
	})
	return eng, plane, sums, segBytes
}

// TestConcurrentReadsDuringCompaction 用真实 goroutine、真实字节拷贝与
// 原子映射切换验证：整理期间并发读到的内容始终与段的 canonical CRC 一致，
// 且多个并发 Compact 调用单飞、无错误。在 -race 下运行。
func TestConcurrentReadsDuringCompaction(t *testing.T) {
	// 先建真实数据面小场景，再用慢搬运器包住同一个 ByteMover。
	eng, plane, sums, segBytes := newLiveStore(t, nil)
	slow := &slowMover{inner: NewByteMover(plane, 4096, 1<<20), delay: time.Millisecond}
	eng.cfg.Mover = slow // 注入慢搬运器（引擎已构造，替换 Mover 即可）

	const readers = 12
	const readsPerReader = 600
	var badReads, readErrors atomic.Int64
	var wgR sync.WaitGroup
	start := make(chan struct{})

	for g := 0; g < readers; g++ {
		wgR.Add(1)
		go func(g int) {
			defer wgR.Done()
			rng := rand.New(rand.NewSource(int64(1000 + g)))
			buf := make([]byte, segBytes)
			<-start
			for k := 0; k < readsPerReader; k++ {
				id := int64(rng.Intn(64))
				t0 := time.Now()
				n, err := eng.Read(id, 0, buf)
				eng.Throttle().ObserveRead(time.Since(t0))
				if err != nil {
					readErrors.Add(1)
					continue
				}
				if int64(n) != segBytes {
					readErrors.Add(1)
					continue
				}
				if crc32.ChecksumIEEE(buf[:n]) != sums[id] {
					badReads.Add(1)
				}
			}
		}(g)
	}

	// 4 个并发整理调用，应单飞加入同一次运行。
	const compactors = 4
	var wgC sync.WaitGroup
	repCh := make(chan *Report, compactors)
	errCh := make(chan error, compactors)
	for c := 0; c < compactors; c++ {
		wgC.Add(1)
		go func() {
			defer wgC.Done()
			<-start
			rep, err := eng.Compact(context.Background())
			repCh <- rep
			errCh <- err
		}()
	}

	close(start)
	wgR.Wait()
	wgC.Wait()
	close(repCh)
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("并发整理出错: %v", err)
		}
	}
	var rid int64 = -1
	for rep := range repCh {
		if rep == nil {
			t.Fatal("整理报告为空")
		}
		if rid == -1 {
			rid = rep.RunID
		} else if rep.RunID != rid {
			t.Fatalf("并发整理未单飞: RunID %d vs %d", rid, rep.RunID)
		}
		if rep.DegreeAfter >= 0.05 {
			t.Fatalf("整理后碎片度 %.5f 未达标", rep.DegreeAfter)
		}
	}
	if bad := badReads.Load(); bad != 0 {
		t.Fatalf("并发读发现 %d 次内容不一致", bad)
	}
	if errs := readErrors.Load(); errs != 0 {
		t.Fatalf("并发读出现 %d 次错误", errs)
	}

	// 静止后全量回读 64 段，逐段核对 CRC。
	for id, want := range sums {
		got, n, err := eng.ReadChecksum(id)
		if err != nil {
			t.Fatalf("回读段 %d 出错: %v", id, err)
		}
		if n != segBytes || got != want {
			t.Fatalf("段 %d 回读不一致: n=%d crc=%08x want %08x", id, n, got, want)
		}
	}
}

// TestReadNotFound 验证未知段与未配置数据面的错误语义。
func TestReadNotFound(t *testing.T) {
	eng, _, _, _ := newLiveStore(t, nil)
	buf := make([]byte, 4096)
	if _, err := eng.Read(9999, 0, buf); err == nil {
		t.Fatal("读不存在的段应报错")
	}
	st := BuildStory(DefaultStoryConfig())
	modelEng, _, _ := st.NewStoryEngine()
	if _, err := modelEng.Read(0, 0, buf); err != ErrNoDataPlane {
		t.Fatalf("无数据面时应返回 ErrNoDataPlane， got %v", err)
	}
}
