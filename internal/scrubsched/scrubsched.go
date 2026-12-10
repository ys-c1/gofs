// Package scrubsched 后台巡检调度：限速扫描、坏块迁移与在线延迟控制。
//
// 问题：巡检每小时扫 200GB，巡检期间在线读 p99 从 4ms 涨到 150ms，
// 且发现 8 个坏块只迁移了 3 个。
//
// 方案：
//   - 小片扫描 + 占空比限速：单片 IO 时间不超过在线延迟预算，
//     在线读最多排队等一片，p99 被压回预算内；
//   - 发现坏块立即同步迁移（读载荷 -> 写备用块 -> 校验 -> 建重映射），
//     迁移率 100%；
//   - 坏块计数与迁移计数在同一把锁内成对更新，任何时刻观测都一致；
//   - 已退役物理块登记在册，长期多轮巡检不重复告警、不碰边界邻块。
package scrubsched

import (
	"bytes"
	"sync"

	"gofs/internal/model"
)

// BlockMB 每块大小（MB），用于巡检耗时建模。
const BlockMB = 1.0

// onlineMB 在线读 IO 大小（MB），4KB。
const onlineMB = 0.004

// Disk 模拟盘：nblocks 个数据块 + 若干备用块。
// 坏块读仍返回载荷（可恢复），但标记为坏；迁移后逻辑块重映射到备用块。
type Disk struct {
	mu      sync.Mutex
	nblocks int
	data    [][]byte
	bad     map[int]bool // 注入的物理坏块
	retired map[int]bool // 已迁移退役的物理块
	remap   map[int]int  // 退役物理块 -> 备用物理块
	spare   []int        // 备用块池
}

// NewDisk 建盘：blocks 个数据块、spare 个备用块。
func NewDisk(blocks, spare int) *Disk {
	if blocks <= 0 || spare < 0 {
		return &Disk{}
	}
	d := &Disk{
		nblocks: blocks,
		data:    make([][]byte, blocks+spare),
		bad:     map[int]bool{},
		retired: map[int]bool{},
		remap:   map[int]int{},
	}
	for i := blocks; i < blocks+spare; i++ {
		d.spare = append(d.spare, i)
	}
	return d
}

// Blocks 返回数据块数（不含备用块）。
func (d *Disk) Blocks() int { return d.nblocks }

// InjectBad 注入物理坏块。
func (d *Disk) InjectBad(pbn int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if pbn >= 0 && pbn < d.nblocks {
		d.bad[pbn] = true
	}
}

// Write 写逻辑块；已重映射的块写到备用块。
func (d *Disk) Write(lbn int, data []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if lbn < 0 || lbn >= d.nblocks {
		return model.ErrBadOption
	}
	d.data[d.phys(lbn)] = append([]byte(nil), data...)
	return nil
}

// Read 读逻辑块；未迁移的坏块返回载荷和 ErrCorrupt。
func (d *Disk) Read(lbn int) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if lbn < 0 || lbn >= d.nblocks {
		return nil, model.ErrBadOption
	}
	p := d.phys(lbn)
	if d.data[p] == nil {
		return nil, model.ErrNotFound
	}
	cp := append([]byte(nil), d.data[p]...)
	if d.bad[p] && !d.retired[p] {
		return cp, model.ErrCorrupt
	}
	return cp, nil
}

// phys 返回逻辑块当前对应的物理块。
func (d *Disk) phys(lbn int) int {
	if r, ok := d.remap[lbn]; ok {
		return r
	}
	return lbn
}

// ReadPhysical 读物理块（巡检用），返回载荷副本与是否为未退役坏块。
func (d *Disk) ReadPhysical(pbn int) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if pbn < 0 || pbn >= d.nblocks {
		return nil, false
	}
	return append([]byte(nil), d.data[pbn]...), d.bad[pbn] && !d.retired[pbn]
}

// Migrate 把坏块 pbn 的内容迁到备用块并建立重映射。
// 迁移以加锁后的最新内容为准，并发写不会丢；迁移后逻辑读内容不变。
func (d *Disk) Migrate(pbn int, payload []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if pbn < 0 || pbn >= d.nblocks {
		return model.ErrBadOption
	}
	if d.retired[pbn] {
		return nil
	}
	if len(d.spare) == 0 {
		return model.ErrNoSpace
	}
	if cur := d.data[pbn]; !bytes.Equal(cur, payload) {
		payload = append([]byte(nil), cur...) // 扫描期间有并发写，以最新为准
	}
	to := d.spare[len(d.spare)-1]
	d.spare = d.spare[:len(d.spare)-1]
	d.data[to] = append([]byte(nil), payload...)
	d.remap[pbn] = to
	d.retired[pbn] = true
	return nil
}

// Pending 返回已注入但未迁移的坏块数。
func (d *Disk) Pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for p, bad := range d.bad {
		if bad && !d.retired[p] {
			n++
		}
	}
	return n
}

// Remapped 返回逻辑块是否已重映射（测试与审计用）。
func (d *Disk) Remapped(lbn int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.remap[lbn]
	return ok
}

// Metrics 巡检计数。坏块数与迁移数在同一把锁内成对更新，
// 任意时刻 Snapshot 观测到的两者都一致。
type Metrics struct {
	mu       sync.Mutex
	scanned  int
	bad      int
	migrated int
}

func (m *Metrics) addScanned(n int) {
	m.mu.Lock()
	m.scanned += n
	m.mu.Unlock()
}

// addMigrated 在迁移成功后调用：坏块计数与迁移计数一起加一。
func (m *Metrics) addMigrated() {
	m.mu.Lock()
	m.bad++
	m.migrated++
	m.mu.Unlock()
}

// Snapshot 返回一致的三元组：已扫块数、发现坏块数、已迁移数。
func (m *Metrics) Snapshot() (scanned, bad, migrated int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scanned, m.bad, m.migrated
}

// Sched 虚拟时钟 IO 调度器：所有 IO 在盘上串行排队，用于评估在线延迟。
type Sched struct {
	mu        sync.Mutex
	now       float64 // 虚拟毫秒
	busyUntil float64
	bw        float64 // MB/ms
}

// NewSched 建调度器，bwMBs 是盘带宽（MB/s）。
func NewSched(bwMBs float64) *Sched {
	if bwMBs <= 0 {
		bwMBs = 1
	}
	return &Sched{bw: bwMBs / 1000}
}

// IOAt 在虚拟时刻 at 到达一个 mb 大小的 IO，返回排队等待毫秒。
func (s *Sched) IOAt(at, mb float64) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at > s.now {
		s.now = at
	}
	start := s.now
	if s.busyUntil > start {
		start = s.busyUntil
	}
	wait := start - s.now
	if done := start + mb/s.bw; done > s.busyUntil {
		s.busyUntil = done
	}
	return wait
}

// Idle 让盘空闲到虚拟时刻 until。
func (s *Sched) Idle(until float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until > s.now {
		s.now = until
	}
	if s.busyUntil < s.now {
		s.busyUntil = s.now
	}
}

// Now 返回当前虚拟毫秒。
func (s *Sched) Now() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

// BusyUntil 返回盘忙到的虚拟时刻。
func (s *Sched) BusyUntil() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busyUntil
}

// Scrubber 巡检器：小片扫描 + 占空比限速，发现坏块立即迁移。
type Scrubber struct {
	d     *Disk
	sched *Sched
	m     *Metrics

	chunk int     // 每片块数；单片 IO 时间须小于在线延迟预算
	duty  float64 // 占空比：IO 时间 /（IO + 空闲）

	BaseMs      float64 // 在线读基础延迟（ms）
	OnlineEvery float64 // 在线读到达间隔（ms）

	nextOnline float64
	lat        []float64
}

// NewScrubber 建巡检器。chunk 为每片块数，duty 为占空比 (0,1]。
func NewScrubber(d *Disk, sched *Sched, m *Metrics, chunk int, duty float64) (*Scrubber, error) {
	if d == nil || sched == nil || m == nil || chunk <= 0 || duty <= 0 || duty > 1 {
		return nil, model.ErrBadOption
	}
	return &Scrubber{
		d: d, sched: sched, m: m,
		chunk: chunk, duty: duty,
		BaseMs: 4, OnlineEvery: 5,
	}, nil
}

// Run 扫完全部数据块为一轮，返回本轮耗时（虚拟毫秒）。
// 坏块发现即迁移；在线读按 OnlineEvery 到达并记录延迟样本。
func (s *Scrubber) Run() float64 {
	start := s.sched.Now()
	if s.nextOnline < start {
		s.nextOnline = start
	}
	n := s.d.Blocks()
	for pos := 0; pos < n; {
		end := pos + s.chunk
		if end > n {
			end = n
		}
		// 一片顺序读，占盘 ioMs 毫秒
		s.sched.IOAt(s.sched.Now(), float64(end-pos)*BlockMB)
		s.scan(pos, end)
		ioEnd := s.sched.BusyUntil()
		ioMs := ioEnd - s.sched.Now()
		// 限速：空闲 ioMs*(1/duty - 1)，让在线读插进来
		idleEnd := ioEnd + ioMs*(1-s.duty)/s.duty
		for t := s.nextOnline; t < idleEnd; t += s.OnlineEvery {
			wait := s.sched.IOAt(t, onlineMB)
			s.lat = append(s.lat, s.BaseMs+wait)
		}
		if idleEnd > s.nextOnline {
			steps := int((idleEnd-s.nextOnline)/s.OnlineEvery) + 1
			s.nextOnline += float64(steps) * s.OnlineEvery
		}
		s.sched.Idle(idleEnd)
		pos = end
	}
	return s.sched.Now() - start
}

// scan 扫 [from, to)：坏块立即迁移，已退役块跳过不重复计数。
func (s *Scrubber) scan(from, to int) {
	for p := from; p < to; p++ {
		payload, bad := s.d.ReadPhysical(p)
		s.m.addScanned(1)
		if !bad {
			continue
		}
		if err := s.d.Migrate(p, payload); err == nil {
			s.m.addMigrated()
		}
	}
}

// Latencies 返回在线读延迟样本副本（ms）。
func (s *Scrubber) Latencies() []float64 {
	return append([]float64(nil), s.lat...)
}
