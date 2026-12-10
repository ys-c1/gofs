package main

import (
	"context"
	"fmt"
	"hash/crc32"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/defrag"
)

// liveResult 是真实 goroutine + 真实字节数据面的并发一致性阶段结果。
type liveResult struct {
	Segments      int           `json:"segments"`
	Reads         int64         `json:"reads"`
	BadReads      int64         `json:"badReads"`
	ReadErrors    int64         `json:"readErrors"`
	Compactors    int           `json:"compactors"`
	CompactorRuns int64         `json:"compactorRuns"`
	CompactorErrs int64         `json:"compactorErrs"`
	RunID         int64         `json:"runId"`
	RealReadP99   time.Duration `json:"realReadP99"`
	Elapsed       time.Duration `json:"elapsed"`
}

// runLiveConsistency 在一个真实内存数据面小场景上，让 8 个读者与 3 个
// 并发整理调用同时运行；搬运器注入 500µs/段延迟以保证窗口重叠。
// 读者每次读整段并核对 CRC，静止后再全量回读。
func runLiveConsistency() liveResult {
	const unit int64 = 4096
	const nSeg = 48
	const blocks int64 = 8 // 32KiB/段
	const stride int64 = 48
	const totalUnits int64 = 4096
	const readers = 8
	const readsPerReader = 500
	const compactors = 3

	plane := defrag.NewMemDataPlane(16 << 20)
	dir := defrag.NewDirectory()
	locs := make([]defrag.Extent, nSeg)
	sums := make(map[int64]uint32, nSeg)
	segBytes := blocks * unit

	for i := int64(0); i < nSeg; i++ {
		loc := defrag.Extent{Start: i * stride, Len: blocks}
		locs[i] = loc
		content := make([]byte, segBytes)
		for j := range content {
			content[j] = byte((i*17 + int64(j)*13) & 0xff)
		}
		if n, err := plane.WriteAt(loc.Start*unit, content); err != nil || int64(n) != segBytes {
			panicf("种子写入失败 seg=%d: %v", i, err)
		}
		sum := crc32.ChecksumIEEE(content)
		sums[i] = sum
		if err := dir.Add(&defrag.Segment{ID: i, Loc: loc, Live: blocks, Sum: sum}); err != nil {
			panicf("目录添加失败: %v", err)
		}
	}
	alloc := defrag.NewAllocator(totalUnits, locs)
	realMover := defrag.NewByteMover(plane, unit, 1<<20)
	slow := &slowMover{inner: realMover, delay: 500 * time.Microsecond}
	eng := defrag.NewEngine(dir, alloc, defrag.Config{
		UnitBytes: unit, StartDegree: 0.08, StopDegree: 0.045,
		BudgetBytes: 20 << 30, PackUnits: 128, QuantumBytes: 1 << 20,
		Mover: slow, Plane: plane,
	})

	var bad, readErr, compErr atomic.Int64
	var runID atomic.Int64
	var wgR, wgC sync.WaitGroup
	start := make(chan struct{})
	latencies := make([]int64, 0, readers*readsPerReader)
	var latMu sync.Mutex

	for g := 0; g < readers; g++ {
		wgR.Add(1)
		go func(g int) {
			defer wgR.Done()
			rng := rand.New(rand.NewSource(int64(700 + g)))
			buf := make([]byte, segBytes)
			local := make([]int64, 0, readsPerReader)
			<-start
			for k := 0; k < readsPerReader; k++ {
				id := int64(rng.Intn(nSeg))
				t0 := time.Now()
				n, err := eng.Read(id, 0, buf)
				d := time.Since(t0)
				eng.Throttle().ObserveRead(d)
				local = append(local, d.Nanoseconds())
				if err != nil || int64(n) != segBytes {
					readErr.Add(1)
					continue
				}
				if crc32.ChecksumIEEE(buf[:n]) != sums[id] {
					bad.Add(1)
				}
			}
			latMu.Lock()
			latencies = append(latencies, local...)
			latMu.Unlock()
		}(g)
	}

	repCh := make(chan *defrag.Report, compactors)
	for c := 0; c < compactors; c++ {
		wgC.Add(1)
		go func() {
			defer wgC.Done()
			<-start
			rep, err := eng.Compact(context.Background())
			if err != nil {
				compErr.Add(1)
				return
			}
			runID.Store(rep.RunID)
			repCh <- rep
		}()
	}

	tBegin := time.Now()
	close(start)
	wgR.Wait()
	wgC.Wait()
	elapsed := time.Since(tBegin)
	close(repCh)
	var runs int64
	for rep := range repCh {
		if rep != nil {
			runs++
		}
	}

	// 静止后全量回读核对。
	for id, want := range sums {
		got, n, err := eng.ReadChecksum(id)
		if err != nil || n != segBytes || got != want {
			panicf("静止回读段 %d 不一致: err=%v n=%d crc=%08x want=%08x", id, err, n, got, want)
		}
	}

	p99 := percentileNS(latencies, 0.99)
	return liveResult{
		Segments: nSeg, Reads: int64(readers * readsPerReader),
		BadReads: bad.Load(), ReadErrors: readErr.Load(),
		Compactors: compactors, CompactorRuns: runs, CompactorErrs: compErr.Load(),
		RunID: runID.Load(), RealReadP99: time.Duration(p99), Elapsed: elapsed,
	}
}

// slowMover 与包内测试的同名类型作用域不同（main 包），这里独立定义。
type slowMover struct {
	inner defrag.Mover
	delay time.Duration
}

func (m *slowMover) Relocate(ctx context.Context, seg *defrag.Segment, src, dst defrag.Extent, q int64, yield func() error) (int64, uint32, error) {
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

func percentileNS(xs []int64, p float64) int64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]int64(nil), xs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(p * float64(len(cp)-1))
	return cp[idx]
}

func panicf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}
