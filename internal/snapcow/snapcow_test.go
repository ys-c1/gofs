package snapcow

import (
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// blockData 生成编号可辨识的固定内容块。
func blockData(tag byte, size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = tag ^ byte(i)
	}
	return b
}

func TestBasicWriteRead(t *testing.T) {
	st := NewStore(8, 16, 64)
	data := blockData(7, 64)
	if err := st.Write(3, data); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, err := st.Read(3)
	if err != nil || string(got) != string(data) {
		t.Fatalf("读回不一致：%v", err)
	}
	if _, err := st.Read(0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("空洞应返回 ErrNotFound，实际 %v", err)
	}
	if err := st.Write(8, data); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("越界写应返回 ErrBadOption，实际 %v", err)
	}
	if err := st.Write(0, make([]byte, 32)); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("块长不符应返回 ErrBadOption，实际 %v", err)
	}
}

// TestNoInPlaceOverwrite 复现故障：240 个共享块被就地覆盖，导致快照读到新值。
// 修复后快照必须始终读到创建时刻的旧值，且 live 与快照物理块不同。
func TestNoInPlaceOverwrite(t *testing.T) {
	const n = 240
	st := NewStore(n, n*2, 64)
	for i := 0; i < n; i++ {
		if err := st.Write(i, blockData(byte('A'+i%26), 64)); err != nil {
			t.Fatalf("初始写 %d 失败：%v", i, err)
		}
	}
	snap := st.Snapshot()

	// 记录快照时刻的物理块号；快照映射不可变，这里借 live 初始值做对照。
	before := make([]int, n)
	for i := range before {
		before[i] = st.PhysicalOf(i)
	}

	for i := 0; i < n; i++ {
		if err := st.Write(i, blockData(byte('Z'-i%26), 64)); err != nil {
			t.Fatalf("快照后写 %d 失败：%v", i, err)
		}
	}

	for i := 0; i < n; i++ {
		old, err := st.SnapshotRead(snap, i)
		if err != nil {
			t.Fatalf("快照读 %d 失败：%v", i, err)
		}
		want := blockData(byte('A'+i%26), 64)
		if string(old) != string(want) {
			t.Fatalf("块 %d 快照被污染：读到新值而非快照值", i)
		}
		cur, _ := st.Read(i)
		if string(cur) == string(old) {
			t.Fatalf("块 %d 未发生 COW，快照与 live 仍是同一份数据", i)
		}
		if p := st.PhysicalOf(i); p == before[i] {
			t.Fatalf("块 %d 被就地覆盖（物理块号未变）", i)
		}
		if st.Refs(before[i]) < 1 {
			t.Fatalf("块 %d 旧物理块引用计数异常：%d", i, st.Refs(before[i]))
		}
	}

	// 再写一轮：旧快照值依然固定不变。
	for i := 0; i < n; i++ {
		if err := st.Write(i, blockData(byte('M'+i%13), 64)); err != nil {
			t.Fatalf("第二轮写 %d 失败：%v", i, err)
		}
	}
	for i := 0; i < n; i++ {
		got, _ := st.SnapshotRead(snap, i)
		want := blockData(byte('A'+i%26), 64)
		if string(got) != string(want) {
			t.Fatalf("第二轮覆盖后块 %d 快照值漂移", i)
		}
	}
}

// TestWriteAmplination 验收：写放大不超过 1.8。
// 零拷贝快照不复制数据块；每次逻辑写无论 COW 与否都只落一次物理写，稳态 WA=1。
func TestWriteAmplification(t *testing.T) {
	const n = 400
	const rounds = 4
	// 每轮快照保留 n 个旧块，最坏需要 rounds*n + n 个物理块。
	st := NewStore(n, n*(rounds+1), 64)
	for round := 0; round < rounds; round++ {
		for i := 0; i < n; i++ {
			if err := st.Write(i, blockData(byte(round*32+i%32), 64)); err != nil {
				t.Fatalf("round %d 写 %d 失败：%v", round, i, err)
			}
		}
		// 每轮结束建快照：建快照本身不应产生任何物理写。
		st.Snapshot()
	}
	amp := st.WriteAmp()
	if amp > 1.8 {
		t.Fatalf("写放大 %.3f 超过 1.8", amp)
	}
	if amp != 1.0 {
		t.Fatalf("每次逻辑写应恰好一次物理写，实际放大 %.3f", amp)
	}
}

// TestSnapshotSpace 验收：快照占用不超过 30%。
func TestSnapshotSpace(t *testing.T) {
	const n = 1000
	// 物理池只给 1.3 倍逻辑容量，若占用失控会先触发 NoSpace。
	st := NewStore(n, n*13/10, 64)
	for i := 0; i < n; i++ {
		if err := st.Write(i, blockData(byte(i%64), 64)); err != nil {
			t.Fatalf("初始写 %d 失败：%v", i, err)
		}
	}
	st.Snapshot()
	// 只改写 24% 的块：快照应恰好保留这 24% 个旧块。
	const overwritten = 240
	for i := 0; i < overwritten; i++ {
		if err := st.Write(i, blockData(byte('X'), 64)); err != nil {
			t.Fatalf("快照后写 %d 失败：%v", i, err)
		}
	}
	used := st.SnapshotBlocks()
	ratio := float64(used) / float64(n)
	if ratio > 0.30 {
		t.Fatalf("快照占用 %.1f%%（%d 块）超过 30%%", ratio*100, used)
	}
	if used != overwritten {
		t.Fatalf("快照应保留 %d 个被改写的旧块，实际 %d", overwritten, used)
	}

	// 未改写的块仍与 live 共享，快照不应为它们另占空间。
	shared := st.PhysicalOf(overwritten + 1)
	if st.Refs(shared) != 2 {
		t.Fatalf("未改写块应被 live 与快照共享（refs=2），实际 refs=%d", st.Refs(shared))
	}
}

// TestDeleteReclaimsSpace 删除快照后独占块立即归还并可复用。
func TestDeleteReclaimsSpace(t *testing.T) {
	const n = 50
	st := NewStore(n, n*2, 64)
	for i := 0; i < n; i++ {
		_ = st.Write(i, blockData(1, 64))
	}
	snap := st.Snapshot()
	for i := 0; i < n; i++ {
		_ = st.Write(i, blockData(2, 64))
	}
	if st.SnapshotBlocks() != n {
		t.Fatalf("快照应独占 %d 个旧块", n)
	}
	if err := st.DeleteSnapshot(snap); err != nil {
		t.Fatalf("删除快照失败：%v", err)
	}
	if err := st.DeleteSnapshot(snap); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
	if st.SnapshotBlocks() != 0 {
		t.Fatalf("删除后快照占用应为 0，实际 %d", st.SnapshotBlocks())
	}
	if _, err := st.SnapshotRead(snap, 0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("删除后快照读应返回 ErrNotFound，实际 %v", err)
	}
	// 归还的块必须能被后续写复用，且不超容量。
	for i := 0; i < n; i++ {
		if err := st.Write(i, blockData(3, 64)); err != nil {
			t.Fatalf("复用空间写 %d 失败：%v", i, err)
		}
	}
}

// TestMultipleSnapshots 多快照链式 COW：每个快照各自冻结，互不影响。
func TestMultipleSnapshots(t *testing.T) {
	st := NewStore(4, 32, 64)
	_ = st.Write(0, blockData(1, 64))
	s1 := st.Snapshot()
	_ = st.Write(0, blockData(2, 64))
	s2 := st.Snapshot()
	_ = st.Write(0, blockData(3, 64))
	s3 := st.Snapshot()
	_ = st.Write(0, blockData(4, 64))

	check := func(snap *Snapshot, tag byte) {
		got, err := st.SnapshotRead(snap, 0)
		if err != nil || string(got) != string(blockData(tag, 64)) {
			t.Fatalf("快照值应为 tag=%d，实际 err=%v", tag, err)
		}
	}
	check(s1, 1)
	check(s2, 2)
	check(s3, 3)
	cur, _ := st.Read(0)
	if string(cur) != string(blockData(4, 64)) {
		t.Fatal("live 值错误")
	}
	// 删中间快照不影响前后快照。
	if err := st.DeleteSnapshot(s2); err != nil {
		t.Fatalf("删除 s2 失败：%v", err)
	}
	check(s1, 1)
	check(s3, 3)
}

// TestNoSpace 物理池耗尽返回 ErrNoSpace，且不破坏已有数据。
func TestNoSpace(t *testing.T) {
	st := NewStore(2, 3, 64)
	_ = st.Write(0, blockData(1, 64))
	_ = st.Write(1, blockData(1, 64))
	st.Snapshot()
	_ = st.Write(0, blockData(2, 64)) // 分配第 3 块，池满
	err := st.Write(1, blockData(2, 64))
	if !errors.Is(err, model.ErrNoSpace) {
		t.Fatalf("池满应返回 ErrNoSpace，实际 %v", err)
	}
	// 写失败是分配前判定，旧值保持不变。
	got, _ := st.Read(1)
	if string(got) != string(blockData(1, 64)) {
		t.Fatal("写失败后旧值被破坏")
	}
}

// TestConcurrentTiming 验收：并发写与快照读的耗时差异不超过 20%。
//
// 快照读无锁、快照持有的块不可变，读写不互相阻塞。用等迭代、等 goroutine
// 数的独占/并发对照，多次取样取最优（消除调度抖动而非掩盖竞争），并预热、
// 关 GC 以隔离真实的同步开销。
func TestConcurrentTiming(t *testing.T) {
	const (
		logical    = 256
		readIters  = 1000000
		writeIters = 100000
		trials     = 4
	)
	newStore := func() (*Store, *Snapshot) {
		st := NewStore(logical, logical*4, 64)
		for i := 0; i < logical; i++ {
			_ = st.Write(i, blockData(byte(i), 64))
		}
		return st, st.Snapshot() // 快照与 live 共享全部块，读路径为稳态形态
	}
	readLoop := func(st *Store, snap *Snapshot, n int) time.Duration {
		start := time.Now()
		for i := 0; i < n; i++ {
			if _, err := st.SnapshotRead(snap, i%logical); err != nil {
				t.Fatalf("快照读失败：%v", err)
			}
		}
		return time.Since(start)
	}
	writeLoop := func(st *Store, n int) time.Duration {
		data := blockData(5, 64)
		start := time.Now()
		for i := 0; i < n; i++ {
			if err := st.Write(i%logical, data); err != nil {
				t.Fatalf("写失败：%v", err)
			}
		}
		return time.Since(start)
	}
	best := func(ds []time.Duration) time.Duration {
		m := ds[0]
		for _, d := range ds[1:] {
			if d < m {
				m = d
			}
		}
		return m
	}
	within20 := func(conc, solo time.Duration) bool {
		d := float64(conc-solo) / float64(solo)
		if d < 0 {
			d = -d
		}
		return d <= 0.20
	}

	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)

	// 预热：让代码路径、栈与内存布局进入稳态。
	warmSt, warmSnap := newStore()
	readLoop(warmSt, warmSnap, readIters)
	writeLoop(warmSt, writeIters)

	// 独占基准。
	soloRead := make([]time.Duration, trials)
	soloWrite := make([]time.Duration, trials)
	for k := 0; k < trials; k++ {
		st, snap := newStore()
		soloRead[k] = readLoop(st, snap, readIters)
		soloWrite[k] = writeLoop(st, writeIters)
	}

	// 并发：一个读 goroutine + 一个写 goroutine 同时跑同一存储。
	concRead := make([]time.Duration, trials)
	concWrite := make([]time.Duration, trials)
	for k := 0; k < trials; k++ {
		st, snap := newStore()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			concRead[k] = readLoop(st, snap, readIters)
		}()
		go func() {
			defer wg.Done()
			concWrite[k] = writeLoop(st, writeIters)
		}()
		wg.Wait()
		// 并发期间快照值必须始终固定。
		want := blockData(0, 64)
		if got, err := st.SnapshotRead(snap, 0); err != nil || string(got) != string(want) {
			t.Fatalf("并发后快照值漂移：err=%v", err)
		}
	}

	sr, cr := best(soloRead), best(concRead)
	sw, cw := best(soloWrite), best(concWrite)
	if !within20(cr, sr) {
		t.Fatalf("快照读耗时差异超 20%%：独占 %v，并发 %v", sr, cr)
	}
	if !within20(cw, sw) {
		t.Fatalf("写耗时差异超 20%%：独占 %v，并发 %v", sw, cw)
	}
	t.Logf("读 独占=%v 并发=%v；写 独占=%v 并发=%v", sr, cr, sw, cw)
}

// TestBoundaryLongRun 验收：边界块上长期运行一致。
// 覆盖首块/末块/池边界，反复建快照、全覆盖改写、删快照，校验数据与引用计数。
func TestBoundaryLongRun(t *testing.T) {
	const (
		logical = 64
		cycles  = 100
	)
	// 任一时刻最多 live n 块 + 一个待删快照保留 n 块，2 倍池足够长期循环复用。
	st := NewStore(logical, logical*2, 64)
	edge := []int{0, 1, logical - 2, logical - 1}

	for c := 0; c < cycles; c++ {
		// 全量写后建快照，保证边界块在快照中有确定值。
		for b := 0; b < logical; b++ {
			if err := st.Write(b, blockData(byte(c), 64)); err != nil {
				t.Fatalf("cycle %d 初始写 %d 失败：%v", c, b, err)
			}
		}
		snap := st.Snapshot()
		for b := 0; b < logical; b++ {
			if err := st.Write(b, blockData(byte(c+1), 64)); err != nil {
				t.Fatalf("cycle %d 全覆盖写 %d 失败：%v", c, b, err)
			}
		}
		// 快照冻结值不变。
		for _, b := range edge {
			got, err := st.SnapshotRead(snap, b)
			if err != nil || string(got) != string(blockData(byte(c), 64)) {
				t.Fatalf("cycle %d 边界块 %d 快照漂移：%v", c, b, err)
			}
		}
		if err := st.DeleteSnapshot(snap); err != nil {
			t.Fatalf("cycle %d 删快照失败：%v", c, err)
		}
	}

	// 所有物理块引用计数必须归 1（只剩 live 映射持有），无泄漏。
	for p := 0; p < logical*2; p++ {
		if r := st.Refs(p); r != 0 && r != 1 {
			t.Fatalf("长期运行后物理块 %d 引用计数异常：%d", p, r)
		}
	}
	if st.SnapshotBlocks() != 0 {
		t.Fatalf("快照全部删除后仍有占用：%d", st.SnapshotBlocks())
	}
	if st.WriteAmp() > 1.8 {
		t.Fatalf("长期运行写放大 %.3f 超标", st.WriteAmp())
	}
}

// TestConcurrentCorrectness 并发读写压力下快照值始终固定、live 值可辨识。
func TestConcurrentCorrectness(t *testing.T) {
	const logical = 32
	st := NewStore(logical, logical*4, 64)
	for i := 0; i < logical; i++ {
		_ = st.Write(i, blockData(0, 64))
	}
	snap := st.Snapshot()
	want := blockData(0, 64)

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				b := (i + id) % logical
				if err := st.Write(b, blockData(byte(id+10), 64)); err != nil {
					t.Errorf("写失败：%v", err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				got, err := st.SnapshotRead(snap, i%logical)
				if err != nil || string(got) != string(want) {
					t.Errorf("并发下快照值漂移：err=%v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func ExampleStore() {
	st := NewStore(4, 8, 16)
	_ = st.Write(0, blockData(1, 16))
	snap := st.Snapshot()
	_ = st.Write(0, blockData(2, 16))
	old, _ := st.SnapshotRead(snap, 0)
	cur, _ := st.Read(0)
	fmt.Printf("snapshot=%d live=%d amp=%.1f\n", old[0], cur[0], st.WriteAmp())
	// Output: snapshot=1 live=2 amp=1.0
}
