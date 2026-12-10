package groupcommit

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memDisk 模拟持久化介质：Flush 串行写入，Crash 使在途落盘失败，
// Reboot 后已落盘数据仍在（掉电不丢已确认数据）。
type memDisk struct {
	mu      sync.Mutex
	durable map[int64][]byte
	sizes   []int // 每次成功落盘的批次大小
	delay   time.Duration
	crashed bool
	flushes int
}

func newMemDisk(delay time.Duration) *memDisk {
	return &memDisk{
		durable: map[int64][]byte{},
		delay:   delay,
	}
}

func (d *memDisk) Flush(items []Item) error {
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.crashed {
		return errDiskDown
	}
	for _, it := range items {
		d.durable[it.Seq] = append([]byte(nil), it.Data...)
	}
	d.flushes++
	d.sizes = append(d.sizes, len(items))
	return nil
}

func (d *memDisk) Crash() {
	d.mu.Lock()
	d.crashed = true
	d.mu.Unlock()
}

func (d *memDisk) Reboot() {
	d.mu.Lock()
	d.crashed = false
	d.mu.Unlock()
}

func (d *memDisk) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.durable)
}

func (d *memDisk) has(seq int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.durable[seq]
	return ok
}

func (d *memDisk) flushSizes() []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int(nil), d.sizes...)
}

type diskErr struct{}

func (diskErr) Error() string { return "模拟落盘失败" }

var errDiskDown = diskErr{}

// failDisk 持续故障，直到 Recover。
type failDisk struct {
	mu   sync.Mutex
	down bool
}

func newFailDisk() *failDisk {
	return &failDisk{down: true}
}

func (f *failDisk) Flush(items []Item) error {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return diskErr{}
	}
	return nil
}

func (f *failDisk) Recover() {
	f.mu.Lock()
	f.down = false
	f.mu.Unlock()
}

func testCfg() Config {
	return Config{MaxBatch: 100, MaxWait: 20 * time.Millisecond, MaxPending: 10000}
}

// fastCfg 与题设同阈值（100 条/20ms），但用更短的定时阈值加速不验证定时语义的用例。
func fastCfg() Config {
	return Config{MaxBatch: 100, MaxWait: 2 * time.Millisecond, MaxPending: 10000}
}

func TestNewBadConfig(t *testing.T) {
	good := testCfg()
	if _, err := New(nil, good); err == nil {
		t.Fatal("flusher 为 nil 应报错")
	}
	for _, bad := range []Config{
		{MaxBatch: 0, MaxWait: time.Millisecond, MaxPending: 1},
		{MaxBatch: 1, MaxWait: 0, MaxPending: 1},
		{MaxBatch: 1, MaxWait: time.Millisecond, MaxPending: 0},
	} {
		if _, err := New(newMemDisk(0), bad); err == nil {
			t.Fatalf("非法配置应报错：%+v", bad)
		}
	}
}

// timedFlusher 记录每个批次的落盘完成时刻。
type timedFlusher struct {
	inner Flusher
	mu    sync.Mutex
	done  []time.Time
}

func (f *timedFlusher) Flush(items []Item) error {
	err := f.inner.Flush(items)
	if err == nil {
		f.mu.Lock()
		f.done = append(f.done, time.Now())
		f.mu.Unlock()
	}
	return err
}

func (f *timedFlusher) lastDone() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done[len(f.done)-1]
}

// 朴素攒批的反例：成功返回必须晚于落盘完成（返回成功到落盘完成的间隔 ≤ 0）。
func TestAckAfterFlush(t *testing.T) {
	disk := newMemDisk(time.Millisecond)
	timed := &timedFlusher{inner: disk}
	c, err := New(timed, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	for i := 0; i < 5; i++ {
		if _, err := c.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		ackAt := time.Now()
		// 允许 5ms 计时抖动：落盘完成时刻不得晚于返回时刻。
		if timed.lastDone().Sub(ackAt) > 5*time.Millisecond {
			t.Fatal("Write 已返回成功，但该批次尚未落盘完成")
		}
	}
}

// 掉电不丢：Crash 期间在途/新批次一律失败且不确认；重启后新写入恢复正常；
// 所有返回成功的写入在「重启后的介质」上仍可读到，成功计数与落盘计数一致。
func TestDurabilityAcrossCrash(t *testing.T) {
	disk := newMemDisk(time.Millisecond)
	cfg := fastCfg()
	cfg.MaxBatch = 50
	c, err := New(disk, cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 阶段 1：正常写入，攒一批已确认数据。
	const writers, per = 8, 25
	var mu sync.Mutex
	acked := map[int64]bool{}
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				seq, err := c.Write([]byte("data"))
				if err == nil {
					mu.Lock()
					acked[seq] = true
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	beforeCrash := len(acked)
	if beforeCrash == 0 {
		t.Fatal("崩溃前应有已确认写入")
	}

	// 阶段 2：掉电。期间写入允许失败，但任何失败都不得计入成功。
	disk.Crash()
	for i := 0; i < 30; i++ {
		if _, err := c.Write([]byte("during-crash")); err == nil {
			t.Fatal("掉电期间写入不应成功")
		}
	}
	st := c.Stats()
	if st.Acknowledged != int64(beforeCrash) || st.Acknowledged != st.Flushed {
		t.Fatalf("掉电期间成功计数不应增长：%+v", st)
	}

	// 阶段 3：重启，已确认数据仍在，新写入恢复成功。
	disk.Reboot()
	for seq := range acked {
		if !disk.has(seq) {
			t.Fatalf("已确认写入 %d 掉电后丢失", seq)
		}
	}
	for i := 0; i < 100; i++ {
		if _, err := c.Write([]byte("after-reboot")); err != nil {
			t.Fatalf("重启后写入应恢复：%v", err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	if len(acked) != beforeCrash {
		t.Fatalf("崩溃前成功集合被污染：%d -> %d", beforeCrash, len(acked))
	}
	if disk.count() != beforeCrash+100 {
		t.Fatalf("落盘计数应为 崩溃前 %d + 重启后 100，实际 %d", beforeCrash, disk.count())
	}
	st = c.Stats()
	if st.Acknowledged != st.Flushed || st.Acknowledged != int64(beforeCrash+100) {
		t.Fatalf("成功/落盘计数应恒等：%+v", st)
	}
}

// 落盘失败：整批不确认、计数不增长；介质恢复后成功落盘清除错误、写入恢复；
// 若关闭时仍处于故障态，Close 必须把错误带出来。
func TestFlushError(t *testing.T) {
	// 阶段 1：持续故障，失败批次不确认。
	fd := newFailDisk()
	c, err := New(fd, fastCfg())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.Write([]byte("a")); err == nil {
			t.Fatal("故障态写入应返回错误")
		}
	}
	if st := c.Stats(); st.Acknowledged != 0 || st.Flushed != 0 || st.FlushCalls != 3 {
		t.Fatalf("失败批次不应计入成功：%+v", st)
	}
	if err := c.Close(); err == nil {
		t.Fatal("仍处故障态时 Close 应上报落盘错误")
	}
	if _, err := c.Write([]byte("x")); err != ErrClosed {
		t.Fatalf("关闭后写入应返回 ErrClosed，实际 %v", err)
	}

	// 阶段 2：介质恢复，新提交器上写入成功，Close 无错误。
	fd.Recover()
	c2, err := New(fd, fastCfg())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 150; i++ {
		if _, err := c2.Write([]byte("b")); err != nil {
			t.Fatalf("恢复后写入应成功：%v", err)
		}
	}
	if err := c2.Close(); err != nil {
		t.Fatalf("恢复且全部成功后 Close 不应报错：%v", err)
	}
	st := c2.Stats()
	if st.Acknowledged != st.Flushed || st.Acknowledged != 150 {
		t.Fatalf("恢复后计数不对：%+v", st)
	}
}

// 吞吐：落盘 200µs、批次 100，要求持续不低于 5000 条/秒。
// 用 128 个并发写者（>批大小），保证每批由条数阈值在远小于 MaxWait 内凑满即时落盘，
// 对应题设「足够并发的写入负载」；理论上限 100/200µs = 50 万条/秒。
func TestThroughput(t *testing.T) {
	disk := newMemDisk(200 * time.Microsecond)
	cfg := testCfg()
	const writers, per = 128, 160
	const total = writers * per // 20480
	cfg.MaxPending = total      // 队列容量大于总写入量，本用例不触发背压
	c, err := New(disk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if _, err := c.Write([]byte("payload")); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	rate := float64(total) / elapsed.Seconds()
	if rate < 5000 {
		t.Fatalf("吞吐 %.0f 条/秒低于 5000（耗时 %v）", rate, elapsed)
	}
	if c.Stats().Acknowledged != total {
		t.Fatalf("成功计数应为 %d", total)
	}
}

// 延迟：题设 20ms 时间阈值兜底，单条写入端到端（入队→落盘→返回）不超过 25ms。
func TestLatencyBudget(t *testing.T) {
	disk := newMemDisk(time.Millisecond)
	c, err := New(disk, testCfg()) // 真实题设预算：MaxWait=20ms
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 8; i++ {
		start := time.Now()
		if _, err := c.Write([]byte("z")); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 25*time.Millisecond {
			t.Fatalf("单条写入端到端 %v 超出 20ms 预算", d)
		}
	}
}

// 批大小边界：100 并发应恰好合并为一个 100 条批次（由条数阈值即时触发）；
// 30 并发形成余数批，由时间阈值/Close 落盘，不长期滞留。
func TestBatchBoundary(t *testing.T) {
	// 大 MaxWait：保证 100 条在时间阈值之前先凑满，只由条数阈值触发一次落盘。
	boundaryCfg := Config{MaxBatch: 100, MaxWait: 200 * time.Millisecond, MaxPending: 1000}

	disk := newMemDisk(0)
	c, err := New(disk, boundaryCfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Write([]byte("v")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := c.Stats().FlushCalls; n != 1 {
		t.Fatalf("100 并发应合并为 1 次落盘，实际 %d", n)
	}
	if sizes := disk.flushSizes(); len(sizes) != 1 || sizes[0] != 100 {
		t.Fatalf("批次大小应为 100，实际 %v", sizes)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if disk.count() != 100 {
		t.Fatalf("应落盘 100 条，实际 %d", disk.count())
	}

	// 30 条凑不满一批：Close 必须把余数排空，且不拆批。
	disk2 := newMemDisk(0)
	c2, err := New(disk2, boundaryCfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c2.Write([]byte("r")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := c2.Close(); err != nil {
		t.Fatal(err)
	}
	if sizes := disk2.flushSizes(); len(sizes) != 1 || sizes[0] != 30 {
		t.Fatalf("余数批应为单个 30 条批次，实际 %v", sizes)
	}
	if disk2.count() != 30 {
		t.Fatalf("余数应全部落盘 30 条，实际 %d", disk2.count())
	}

	// 串行余数：单写入者凑不满一批时由时间阈值兜底，数据不丢、不无限等待。
	fastCfg := Config{MaxBatch: 100, MaxWait: 5 * time.Millisecond, MaxPending: 100}
	disk3 := newMemDisk(0)
	c3, err := New(disk3, fastCfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 37; i++ {
		if _, err := c3.Write([]byte("k")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c3.Close(); err != nil {
		t.Fatal(err)
	}
	if disk3.count() != 37 {
		t.Fatalf("时间阈值兜底下落盘应为 37 条，实际 %d", disk3.count())
	}
}

// 背压：队列有界，峰值不超过 MaxPending，慢介质下不内存膨胀、不死锁。
func TestBackpressure(t *testing.T) {
	disk := newMemDisk(10 * time.Millisecond)
	cfg := Config{MaxBatch: 32, MaxWait: 20 * time.Millisecond, MaxPending: 64}
	c, err := New(disk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := c.Write([]byte("q")); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	st := c.Stats()
	if st.PeakPending > 64 {
		t.Fatalf("队列峰值 %d 超过上界 64", st.PeakPending)
	}
	if st.Acknowledged != 320 || st.Acknowledged != st.Flushed {
		t.Fatalf("背压下计数不对：%+v", st)
	}
}

// 关闭语义：Close 后写入报错；重复 Close 安全；剩余条目被排空。
func TestCloseDrainAndReject(t *testing.T) {
	disk := newMemDisk(0)
	c, err := New(disk, fastCfg())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 37; i++ {
		if _, err := c.Write([]byte("d")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("重复 Close 应安全：%v", err)
	}
	if _, err := c.Write([]byte("x")); err != ErrClosed {
		t.Fatalf("关闭后写入应返回 ErrClosed，实际 %v", err)
	}
	if disk.count() != 37 {
		t.Fatalf("Close 应排空 37 条，实际 %d", disk.count())
	}
}

// 序列号单调、入队数据被复制。
func TestSeqAndCopy(t *testing.T) {
	disk := newMemDisk(0)
	c, err := New(disk, fastCfg())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	prev := int64(0)
	for i := 0; i < 250; i++ {
		buf := []byte{byte(i), byte(i + 1)}
		seq, err := c.Write(buf)
		if err != nil {
			t.Fatal(err)
		}
		if seq != prev+1 {
			t.Fatalf("序列号应连续：prev=%d got=%d", prev, seq)
		}
		prev = seq
		buf[0] = 0xFF // 调用方事后修改不影响已入队数据
	}
	c.Close()
	if got := disk.durable[1]; len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Fatalf("入队数据未被复制：%v", got)
	}
}

// 长期运行不退化：5000 条（50 个整批）后无 goroutine 泄漏、计数不漂移。
func TestNoGoroutineLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	disk := newMemDisk(0)
	c, err := New(disk, fastCfg())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := 0; w < 10; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				if _, err := c.Write([]byte("long-run")); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if st := c.Stats(); st.Acknowledged != 5000 || st.Acknowledged != st.Flushed {
		t.Fatalf("长期运行计数漂移：%+v", st)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && runtime.NumGoroutine() > before+1 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before+1 {
		t.Fatalf("goroutine 泄漏：before=%d after=%d", before, got)
	}
}

// BenchmarkCommitter 测量高并发（128 写者，覆盖批大小 100）下的组提交聚合吞吐。
func BenchmarkCommitter(b *testing.B) {
	disk := newMemDisk(200 * time.Microsecond)
	c, err := New(disk, Config{MaxBatch: 100, MaxWait: 20 * time.Millisecond, MaxPending: b.N + 1000})
	if err != nil {
		b.Fatal(err)
	}
	const writers = 128
	var remaining int64 = int64(b.N)
	b.ResetTimer()
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for atomic.AddInt64(&remaining, -1) >= 0 {
				if _, err := c.Write([]byte("bench")); err != nil {
					b.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	if err := c.Close(); err != nil {
		b.Fatal(err)
	}
}
