package defrag

import (
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

// Snapshot 是某一时刻段 ID -> 物理位置/校验和的不可变映射。
//
// 读路径取到快照后在锁外读数据面：整理切换映射用一次原子指针替换
// 发布新快照，因此读者要么看到完整的旧位置、要么看到完整的新位置，
// 绝不会看到“新映射 + 旧数据”或半切换状态。
type Snapshot struct {
	version uint64
	locs    map[int64]Extent
	sums    map[int64]uint32
	lives   map[int64]int64
}

// Version 返回快照版本号。
func (s *Snapshot) Version() uint64 { return s.version }

// Resolve 返回段当前物理区间。
func (s *Snapshot) Resolve(id int64) (Extent, bool) {
	if s == nil {
		return Extent{}, false
	}
	e, ok := s.locs[id]
	return e, ok
}

// Sum 返回段内容校验和。
func (s *Snapshot) Sum(id int64) (uint32, bool) {
	if s == nil {
		return 0, false
	}
	v, ok := s.sums[id]
	return v, ok
}

// SumMust 返回段内容校验和，不存在时返回 0。
func (s *Snapshot) SumMust(id int64) uint32 {
	v, _ := s.Sum(id)
	return v
}

// Live 返回段有效单位数。
func (s *Snapshot) Live(id int64) (int64, bool) {
	if s == nil {
		return 0, false
	}
	v, ok := s.lives[id]
	return v, ok
}

// Directory 维护段元数据与版本化映射。
type Directory struct {
	// snap 用 atomic.Pointer 发布不可变快照。
	snap atomic.Pointer[Snapshot]

	// mu 保护 segments 的可变字段与快照构造；读路径只走原子快照。
	mu       sync.Mutex
	segments map[int64]*Segment
	version  uint64

	// drainMu 是读者排空闸门：读操作持 RLock，源区间回收前拿 Lock，
	// 保证所有解析到旧位置的在读请求都已结束。
	drainMu sync.RWMutex
}

// NewDirectory 建空目录。
func NewDirectory() *Directory {
	d := &Directory{segments: map[int64]*Segment{}}
	d.publishLocked(nil)
	return d
}

// Add 注册一个段并发布初始快照。
func (d *Directory) Add(s *Segment) error {
	if s == nil || s.ID < 0 {
		return model.ErrBadOption
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.segments[s.ID]; exists {
		return model.ErrInUse
	}
	cp := *s
	d.segments[s.ID] = &cp
	d.publishLocked(d.segments)
	return nil
}

// Remove 删除段（churn 用）并发布新快照。
func (d *Directory) Remove(id int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.segments[id]; !ok {
		return false
	}
	delete(d.segments, id)
	d.publishLocked(d.segments)
	return true
}

// Get 返回段元数据的副本。
func (d *Directory) Get(id int64) (*Segment, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.segments[id]
	if !ok {
		return nil, false
	}
	cp := *s
	return &cp, true
}

// All 返回所有段元数据副本（按 ID 排序由调用方需要时处理）。
func (d *Directory) All() []*Segment {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*Segment, 0, len(d.segments))
	for _, s := range d.segments {
		cp := *s
		out = append(out, &cp)
	}
	return out
}

// Count 返回段数。
func (d *Directory) Count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.segments)
}

// Snapshot 返回当前不可变快照。
func (d *Directory) Snapshot() *Snapshot { return d.snap.Load() }

// EnterRead/LeaveRead 包住一次数据面读，配合 DrainReaders 做旧区间排空。
func (d *Directory) EnterRead() { d.drainMu.RLock() }
func (d *Directory) LeaveRead() { d.drainMu.RUnlock() }

// DrainReaders 等待所有已进入读临界区的请求结束。
func (d *Directory) DrainReaders() {
	d.drainMu.Lock()
	d.drainMu.Unlock()
}

// Switch 原子发布一批段的新位置（搬迁校验通过后调用）。
// switches: segmentID -> 新物理区间；同时更新段元数据状态。
func (d *Directory) Switch(switches map[int64]Extent, state SegmentState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, loc := range switches {
		s, ok := d.segments[id]
		if !ok {
			continue
		}
		s.Loc = loc
		s.State = state
	}
	d.publishLocked(d.segments)
}

// MarkState 更新段状态（不改变映射）。
func (d *Directory) MarkState(id int64, state SegmentState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.segments[id]; ok {
		s.State = state
	}
}

// MarkPacked 标记段是否已进入紧凑打包布局（不影响发布的快照内容）。
func (d *Directory) MarkPacked(id int64, packed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.segments[id]; ok {
		s.Packed = packed
	}
}

// publishLocked 由调用方持 mu；根据 segments 构造并原子发布快照。
func (d *Directory) publishLocked(segs map[int64]*Segment) {
	d.version++
	sn := &Snapshot{
		version: d.version,
		locs:    make(map[int64]Extent, len(segs)),
		sums:    make(map[int64]uint32, len(segs)),
		lives:   make(map[int64]int64, len(segs)),
	}
	for id, s := range segs {
		sn.locs[id] = s.Loc
		sn.sums[id] = s.Sum
		sn.lives[id] = s.Live
	}
	d.snap.Store(sn)
}
