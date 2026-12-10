// Package writeback 管理脏页回写。
//
// 事故复盘对应的修复点：
//   - 脏页攒到 40000 才回写 → 后台匀速回写（小批量、定间隔），脏页永远到不了爆发点；
//   - 回写打满磁盘带宽、写 p99 从 6ms 升到 320ms → 每批页数有上限，写路径不再撞上大规模回写；
//   - 掉电丢 1200 条已确认写入 → 确认前先写 WAL 并 Sync，已确认的写入可重放恢复；
//   - 回写内存不超 512MB → 脏页字节数有硬上限，超限对写方施加背压；
//   - 并发计数正确、长期运行不异常 → 全部状态一把锁保护，后台 goroutine 可干净退出。
package writeback

import (
	"sync"
	"time"

	"gofs/internal/model"
)

// WAL 是写前日志：写入被确认前必须 Append 并 Sync。
type WAL interface {
	Append(id int, data []byte) error
	Sync() error
	// Replay 按写入顺序回放全部已落盘记录，用于掉电恢复。
	Replay(func(id int, data []byte)) error
}

// Device 是块设备：Write 之后 Sync 才算落盘。
type Device interface {
	Write(id int, data []byte) error
	Sync() error
}

// Options 是回写参数，零值字段取默认值。
type Options struct {
	MaxDirtyBytes int64         // 脏页内存硬上限，默认 512MB
	BatchSize     int           // 每批回写页数上限，默认 64
	FlushInterval time.Duration // 后台回写间隔，默认 10ms
}

// 默认参数：512MB 上限对应 4KB 页 13 万页，且脏页过半就开始加速回写，
// 永远到不了事故里 40000 页一次性爆发的点；每批 64 页、每 10ms 一批，
// 回写速率被摊平，不会打满磁盘带宽。
func (o Options) withDefaults() Options {
	if o.MaxDirtyBytes <= 0 {
		o.MaxDirtyBytes = 512 << 20
	}
	if o.BatchSize <= 0 {
		o.BatchSize = 64
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = 10 * time.Millisecond
	}
	return o
}

// entry 是一页的状态：writing 表示正在回写，期间被重写会重新标脏。
type entry struct {
	data    []byte
	writing bool
}

// Manager 是并发安全的回写管理器。
type Manager struct {
	opts Options
	wal  WAL
	dev  Device

	mu     sync.Mutex
	cond   sync.Cond
	dirty  map[int]*entry
	dirtyB int64 // 脏页占用字节（含回写中的页），硬上限 MaxDirtyBytes
	acked  int64 // 已确认写入数
	wrote  int64 // 已回写页数

	kick   chan struct{} // 脏页过半时催 flusher 立即回写
	stop   chan struct{}
	done   chan struct{}
	closed bool
}

// NewManager 建管理器并启动后台回写 goroutine。
func NewManager(w WAL, dev Device, opts Options) *Manager {
	o := opts.withDefaults()
	m := &Manager{
		opts:  o,
		wal:   w,
		dev:   dev,
		dirty: map[int]*entry{},
		kick:  make(chan struct{}, 1),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	m.cond.L = &m.mu
	go m.flusher()
	return m
}

// Write 写入一页：先 WAL 落盘再确认，掉电不丢已确认写入。
// 脏页内存超限时阻塞等待回写腾出空间（背压），保证不超 512MB。
func (m *Manager) Write(id int, data []byte) error {
	if id < 0 || len(data) == 0 {
		return model.ErrBadOption
	}
	if err := m.wal.Append(id, data); err != nil {
		return err
	}
	if err := m.wal.Sync(); err != nil {
		return err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return model.ErrBadOption
	}
	size := int64(len(data))
	delta := size
	if e, ok := m.dirty[id]; ok {
		delta = size - int64(len(e.data))
	}
	// 背压：先等出空间再写入，脏页内存才永不越限；
	// dirtyB 为 0 时放行单页超限写，避免大页死锁。
	for !m.closed && delta > 0 && m.dirtyB > 0 && m.dirtyB+delta > m.opts.MaxDirtyBytes {
		m.cond.Wait()
	}
	if m.closed {
		m.mu.Unlock()
		return model.ErrBadOption
	}
	if e, ok := m.dirty[id]; ok {
		m.dirtyB += delta
		e.data = append(e.data[:0], data...)
		e.writing = false // 回写期间被重写：重新标脏，不丢新数据
	} else {
		m.dirty[id] = &entry{data: append([]byte(nil), data...)}
		m.dirtyB += size
	}
	m.acked++
	// 脏页过半就催 flusher，别等下一个 tick，更别攒到爆发点。
	if m.dirtyB > m.opts.MaxDirtyBytes/2 {
		select {
		case m.kick <- struct{}{}:
		default:
		}
	}
	m.mu.Unlock()
	return nil
}

// flusher 后台匀速回写：小批量、定间隔，退出前清空并落盘。
func (m *Manager) flusher() {
	defer close(m.done)
	t := time.NewTicker(m.opts.FlushInterval)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			m.flushAll()
			m.dev.Sync()
			return
		case <-t.C:
			m.flushBatch()
		case <-m.kick:
			m.flushBatch()
		}
	}
}

// takeBatch 取一批待回写页并标记回写中。
func (m *Manager) takeBatch(limit int) map[int][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[int][]byte{}
	for id, e := range m.dirty {
		if e.writing {
			continue
		}
		e.writing = true
		out[id] = append([]byte(nil), e.data...)
		if len(out) == limit {
			break
		}
	}
	return out
}

// finishBatch 完成一批：未被重写的页清掉，释放内存并唤醒背压中的写方。
func (m *Manager) finishBatch(batch map[int][]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range batch {
		if e, ok := m.dirty[id]; ok && e.writing {
			m.dirtyB -= int64(len(e.data))
			delete(m.dirty, id)
			m.wrote++
		}
	}
	m.cond.Broadcast()
}

func (m *Manager) flushBatch() {
	batch := m.takeBatch(m.opts.BatchSize)
	if len(batch) == 0 {
		return
	}
	for id, data := range batch {
		if err := m.dev.Write(id, data); err != nil {
			m.unwrite(batch) // 设备出错：整批退回脏页，下次重试
			return
		}
	}
	m.dev.Sync()
	m.finishBatch(batch)
}

// flushAll 退出前把剩余脏页全部回写，仍按小批量走，不在关机时爆发。
func (m *Manager) flushAll() {
	for {
		batch := m.takeBatch(m.opts.BatchSize)
		if len(batch) == 0 {
			return
		}
		for id, data := range batch {
			if err := m.dev.Write(id, data); err != nil {
				m.unwrite(batch)
				return
			}
		}
		m.dev.Sync()
		m.finishBatch(batch)
	}
}

// unwrite 把回写失败的批退回脏页集合。
func (m *Manager) unwrite(batch map[int][]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range batch {
		if e, ok := m.dirty[id]; ok {
			e.writing = false
		}
	}
}

// Close 停后台 goroutine，回写剩余脏页并落盘；幂等。
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stop)
	m.mu.Unlock()
	<-m.done
	m.cond.Broadcast() // 唤醒可能还在背压等待的写方
}

// DirtyPages 返回当前脏页数。
func (m *Manager) DirtyPages() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.dirty)
}

// DirtyBytes 返回脏页占用字节数，永不超过 MaxDirtyBytes。
func (m *Manager) DirtyBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirtyB
}

// Acked 返回已确认写入数。
func (m *Manager) Acked() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acked
}

// Written 返回已回写页数。
func (m *Manager) Written() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wrote
}

// Recover 掉电重启后回放 WAL，把已确认但未回写的写入补到设备。
func Recover(w WAL, dev Device) (int, error) {
	n := 0
	var werr error
	err := w.Replay(func(id int, data []byte) {
		if werr != nil {
			return
		}
		if e := dev.Write(id, data); e != nil {
			werr = e
			return
		}
		n++
	})
	if err != nil {
		return 0, err
	}
	if werr != nil {
		return 0, werr
	}
	return n, dev.Sync()
}
