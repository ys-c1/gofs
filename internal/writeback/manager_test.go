package writeback

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"time"
)

// walRec 是一条日志记录。
type walRec struct {
	id   int
	data []byte
}

// fakeWAL 模拟写前日志：Append 先进内存，Sync 才落盘；掉电丢未 Sync 部分。
type fakeWAL struct {
	mu      sync.Mutex
	pending []walRec
	durable []walRec
}

func (w *fakeWAL) Append(id int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, walRec{id, append([]byte(nil), data...)})
	return nil
}

func (w *fakeWAL) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.durable = append(w.durable, w.pending...)
	w.pending = nil
	return nil
}

func (w *fakeWAL) Replay(fn func(id int, data []byte)) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.durable {
		fn(r.id, r.data)
	}
	return nil
}

// crash 模拟掉电：未 Sync 的日志丢失。
func (w *fakeWAL) crash() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = nil
}

// fakeDev 模拟块设备：Write 进缓存，Sync 才落盘；掉电丢未 Sync 部分。
type fakeDev struct {
	mu        sync.Mutex
	pending   map[int][]byte
	durable   map[int][]byte
	curBatch  int // 距上次 Sync 的 Write 数
	maxBatch  int // 历史最大，验证回写不爆发
	delay     time.Duration
	gate      chan struct{} // 非空时第一个 Write 阻塞，用于构造回写窗口
	gateArmed bool
	started   chan struct{}
}

func newFakeDev() *fakeDev {
	return &fakeDev{
		pending: map[int][]byte{},
		durable: map[int][]byte{},
		started: make(chan struct{}),
	}
}

func (d *fakeDev) Write(id int, data []byte) error {
	d.mu.Lock()
	if d.gate != nil && !d.gateArmed {
		d.gateArmed = true
		close(d.started)
		gate := d.gate
		d.mu.Unlock()
		<-gate // 阻塞在回写窗口里，等测试重新写同一页
		d.mu.Lock()
	}
	d.pending[id] = append([]byte(nil), data...)
	d.curBatch++
	if d.curBatch > d.maxBatch {
		d.maxBatch = d.curBatch
	}
	d.mu.Unlock()
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	return nil
}

func (d *fakeDev) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, data := range d.pending {
		d.durable[id] = data
	}
	d.pending = map[int][]byte{}
	d.curBatch = 0
	return nil
}

// crash 模拟掉电：设备缓存里未落盘的页丢失。
func (d *fakeDev) crash() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending = map[int][]byte{}
}

func (d *fakeDev) durableGet(id int) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.durable[id]
	return v, ok
}

func (d *fakeDev) durableLen() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.durable)
}

func (d *fakeDev) maxBatchSeen() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxBatch
}

// 并发写入计数正确：8 协程 × 200 页，确认数、回写数、落盘数必须一致。
func TestConcurrentCount(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	m := NewManager(wal, dev, Options{BatchSize: 32, FlushInterval: time.Millisecond})
	const workers, per = 8, 200
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				id := g*per + i
				if err := m.Write(id, []byte(fmt.Sprintf("v-%d", id))); err != nil {
					t.Errorf("写入失败：%v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	m.Close()
	if got := m.Acked(); got != workers*per {
		t.Fatalf("确认数应为 %d：%d", workers*per, got)
	}
	if got := m.Written(); got != workers*per {
		t.Fatalf("回写数应为 %d：%d", workers*per, got)
	}
	if got := m.DirtyPages(); got != 0 {
		t.Fatalf("退出后不应有脏页：%d", got)
	}
	if got := dev.durableLen(); got != workers*per {
		t.Fatalf("落盘页数应为 %d：%d", workers*per, got)
	}
}

// 回写内存有硬上限：超限的写方被背压，采样期间 DirtyBytes 永不越限。
func TestDirtyMemoryBound(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	dev.delay = time.Millisecond // 慢设备，逼出背压
	const cap = 4 * 16           // 4 页 × 16 字节
	m := NewManager(wal, dev, Options{
		MaxDirtyBytes: cap,
		BatchSize:     2,
		FlushInterval: time.Millisecond,
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 64; i++ {
			if err := m.Write(i, bytes.Repeat([]byte{byte(i)}, 16)); err != nil {
				t.Errorf("写入失败：%v", err)
				return
			}
		}
	}()
	var maxSeen int64
	for {
		select {
		case <-done:
			goto drained
		default:
			if b := m.DirtyBytes(); b > maxSeen {
				maxSeen = b
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
drained:
	m.Close()
	if maxSeen > cap {
		t.Fatalf("脏页内存超上限 %d：峰值 %d", cap, maxSeen)
	}
	if got := dev.durableLen(); got != 64 {
		t.Fatalf("64 页应全部落盘：%d", got)
	}
}

// 掉电不丢已确认写入：1200 条确认后掉电，WAL 重放全部找回。
func TestCrashRecovery(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	m := NewManager(wal, dev, Options{BatchSize: 16, FlushInterval: time.Hour}) // 不主动回写，最坏情况
	const n = 1200
	for i := 0; i < n; i++ {
		if err := m.Write(i, []byte(fmt.Sprintf("rec-%d", i))); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	// 掉电：设备缓存与未 Sync 日志全丢。
	dev.crash()
	wal.crash()
	m.Close()

	// 重启恢复：回放 WAL，已确认的 1200 条一条不能少。
	recovered, err := Recover(wal, dev)
	if err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	if recovered != n {
		t.Fatalf("应恢复 %d 条：%d", n, recovered)
	}
	for i := 0; i < n; i++ {
		v, ok := dev.durableGet(i)
		if !ok || string(v) != fmt.Sprintf("rec-%d", i) {
			t.Fatalf("第 %d 条丢失或不对：%q %v", i, v, ok)
		}
	}
}

// 回写不爆发：任意两次 Sync 之间的设备写入数不超过 BatchSize。
func TestBatchBounded(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	m := NewManager(wal, dev, Options{BatchSize: 16, FlushInterval: time.Millisecond})
	for i := 0; i < 500; i++ {
		if err := m.Write(i, []byte("x")); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	m.Close()
	if got := dev.maxBatchSeen(); got > 16 {
		t.Fatalf("单批回写不应超 16 页：%d", got)
	}
}

// 回写期间同一页被重写：新数据不丢，最终落盘的是新值。
func TestReDirtyDuringFlush(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	dev.gate = make(chan struct{})
	m := NewManager(wal, dev, Options{BatchSize: 4, FlushInterval: time.Millisecond})
	if err := m.Write(1, []byte("old")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	<-dev.started // 页 1 正在回写中
	if err := m.Write(1, []byte("new")); err != nil {
		t.Fatalf("重写失败：%v", err)
	}
	close(dev.gate) // 放行回写
	m.Close()
	v, ok := dev.durableGet(1)
	if !ok || string(v) != "new" {
		t.Fatalf("最终落盘应为 new：%q %v", v, ok)
	}
}

// 长期运行不异常：空转多轮 tick 后干净退出，Close 幂等。
func TestIdleAndDoubleClose(t *testing.T) {
	wal, dev := &fakeWAL{}, newFakeDev()
	m := NewManager(wal, dev, Options{FlushInterval: time.Millisecond})
	time.Sleep(50 * time.Millisecond) // 空转约 50 个 tick
	m.Close()
	m.Close()
	if m.Acked() != 0 || m.Written() != 0 || m.DirtyPages() != 0 {
		t.Fatalf("空转后计数应全零：%d %d %d", m.Acked(), m.Written(), m.DirtyPages())
	}
	if err := m.Write(1, []byte("x")); err == nil {
		t.Fatalf("关闭后写入应报错")
	}
}
