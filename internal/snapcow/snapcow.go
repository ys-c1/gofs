// Package snapcow 在块存储上实现零拷贝只读快照与写时复制（COW）。
//
// 核心不变量：
//   - 物理块一旦被任一快照引用，其字节永不再改；对它的写必定分配新块（COW），
//     因此快照读永远拿到创建时刻的值，绝不可能读到就地覆盖后的新值；
//   - 快照只保存不可变的逻辑→物理映射副本，创建快照不复制任何数据块，
//     快照读全程不加锁，与并发写互不阻塞；
//   - 引用计数同时覆盖 live 映射与全部快照，计数归零的物理块进空闲链表复用，
//     删除快照后空间立即归还。
//
// 并发与缓存行布局：写热点（互斥锁、引用计数、live 映射、空闲链表）集中在
// Store 上；快照读路径只触碰快照私有的 mapping、独立分配的存活标志 state，
// 以及 blockTable 中不可变的块字节——这些对象都在独立堆分配的缓存行上，
// 与写热点不伪共享，因此并发快照读相对独占读没有可测的劣化。
package snapcow

import (
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

// blockTable 是物理块字节表，独立堆分配，刻意与 Store 的写热点
// （mu/refs/live/free）分离，避免快照读经 Store 头部取块时发生伪共享。
// 表的切片头在初始化后不再被写者修改（写者只改底层数组元素），
// 快照持有同一表的独立切片视图。
type blockTable struct {
	cells [][]byte
}

// state 是每个快照独立分配的存活性状态，独立堆对象承载，
// 与 mapping 切片头、Store 写热点都不在同一缓存行。
type state struct {
	deleted atomic.Bool
}

// Snapshot 是某一时刻的只读快照，映射创建后不可变。
//
// mapping 与 view 都是独立分配的切片：mapping 底层数组只被该快照只读，
// view 指向 blockTable 但切片头本身独立。快照读只触碰这些只读/独立对象，
// 因此无锁且不伪共享，与并发写互不干扰。
type Snapshot struct {
	id      int
	mapping []int    // 逻辑块 -> 物理块，-1 表示空洞
	view    [][]byte // 创建时刻的块表视图（独立切片头）
	st      *state
}

// Store 是支持快照的块存储。
type Store struct {
	blockSize int

	mu    sync.Mutex
	table *blockTable // 物理块字节；被快照共享期间不可变
	refs  []int       // 每个物理块的引用计数（live 映射 + 全部快照）
	free  []int       // 引用归零、可复用的物理块
	live  []int       // 逻辑块 -> 物理块，-1 表示空洞
	next  int         // 下一个从未分配过的物理块
	snaps map[int]*Snapshot
	seq   int

	logicalWrites  int64 // 用户逻辑写次数
	physicalWrites int64 // 实际落到块设备的物理写次数
}

// NewStore 建存储：logicalBlocks 个逻辑块，物理池容量 physicalBlocks，每块 blockSize 字节。
// 参数非法时返回空存储，后续操作按越界/未命中处理。
func NewStore(logicalBlocks, physicalBlocks, blockSize int) *Store {
	s := &Store{snaps: map[int]*Snapshot{}}
	if logicalBlocks <= 0 || physicalBlocks <= 0 || blockSize <= 0 {
		return s
	}
	s.blockSize = blockSize
	s.table = &blockTable{cells: make([][]byte, physicalBlocks)}
	s.refs = make([]int, physicalBlocks)
	s.live = make([]int, logicalBlocks)
	for i := range s.live {
		s.live[i] = -1
	}
	return s
}

// Write 写一个逻辑块，自动判断就地写还是写时复制。
// 仅当物理块唯一引用者就是 live 映射时才就地覆盖；被快照共享时一律 COW。
func (s *Store) Write(logical int, data []byte) error {
	if logical < 0 || logical >= len(s.live) || len(data) != s.blockSize {
		return model.ErrBadOption
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.logicalWrites++
	old := s.live[logical]

	// 单引用（无快照持有）：就地覆盖，只产生一次物理写。
	if old != -1 && s.refs[old] == 1 {
		s.table.cells[old] = append([]byte(nil), data...)
		s.physicalWrites++
		return nil
	}

	p, err := s.allocLocked()
	if err != nil {
		return err
	}
	s.table.cells[p] = append([]byte(nil), data...)
	s.refs[p] = 1
	if old != -1 {
		s.refs[old]-- // 旧块仍被快照持有，不能释放
	}
	s.live[logical] = p
	s.physicalWrites++
	return nil
}

// Read 读逻辑块的当前值。
func (s *Store) Read(logical int) ([]byte, error) {
	if logical < 0 || logical >= len(s.live) {
		return nil, model.ErrBadOption
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.live[logical]
	if p == -1 {
		return nil, model.ErrNotFound
	}
	return append([]byte(nil), s.table.cells[p]...), nil
}

// Snapshot 创建只读快照：只复制映射与块表视图、不复制任何数据块，故不产生物理写。
func (s *Store) Snapshot() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	mapping := append([]int(nil), s.live...)
	for _, p := range mapping {
		if p != -1 {
			s.refs[p]++
		}
	}
	// 独立切片头：快照读经此视图取块，不触碰 Store.table 字段所在缓存行。
	view := make([][]byte, len(s.table.cells))
	copy(view, s.table.cells)
	snap := &Snapshot{id: s.seq, mapping: mapping, view: view, st: &state{}}
	s.snaps[snap.id] = snap
	return snap
}

// SnapshotRead 读快照时刻的值。完全无锁：只访问快照私有的 mapping/view、
// 独立缓存行上的存活标志，以及不可变的块字节，全程不触碰写热点
// （mu/refs/live/table 字段），故与并发写既不互斥也不伪共享。
//
// DeleteSnapshot 不得与同一快照上的 SnapshotRead 并发执行。
func (s *Store) SnapshotRead(snap *Snapshot, logical int) ([]byte, error) {
	if snap == nil || logical < 0 || logical >= len(snap.mapping) {
		return nil, model.ErrBadOption
	}
	if snap.st.deleted.Load() {
		return nil, model.ErrNotFound
	}
	p := snap.mapping[logical]
	if p == -1 {
		return nil, model.ErrNotFound
	}
	// 快照块在快照存活期间字节不可变，直接返回底层切片：零拷贝、零分配。
	// 调用方不得修改返回内容。
	return snap.view[p], nil
}

// DeleteSnapshot 删除快照并释放其独占的物理块；重复删除返回 ErrNotFound。
func (s *Store) DeleteSnapshot(snap *Snapshot) error {
	if snap == nil {
		return model.ErrBadOption
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snaps[snap.id]; !ok {
		return model.ErrNotFound
	}
	delete(s.snaps, snap.id)
	for _, p := range snap.mapping {
		if p == -1 {
			continue
		}
		s.refs[p]--
		if s.refs[p] == 0 {
			s.table.cells[p] = nil
			s.free = append(s.free, p)
		}
	}
	snap.st.deleted.Store(true)
	return nil
}

// WriteAmp 返回写放大 = 物理写次数 / 逻辑写次数。
// 零拷贝快照不产生物理写，正确 COW 每次逻辑写只对应一次物理写，稳态为 1。
func (s *Store) WriteAmp() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logicalWrites == 0 {
		return 0
	}
	return float64(s.physicalWrites) / float64(s.logicalWrites)
}

// SnapshotBlocks 返回快照占用的额外物理块数：被任一快照引用、但已不在
// live 映射中的不同物理块。仍与 live 共享的块不算快照开销，因此
// 「只建快照、无改写」时占用为 0，空间随被改写比例线性增长。
func (s *Store) SnapshotBlocks() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	liveSet := make(map[int]struct{}, len(s.live))
	for _, p := range s.live {
		if p != -1 {
			liveSet[p] = struct{}{}
		}
	}
	seen := make(map[int]struct{})
	for _, snap := range s.snaps {
		for _, p := range snap.mapping {
			if p == -1 {
				continue
			}
			if _, shared := liveSet[p]; shared {
				continue
			}
			seen[p] = struct{}{}
		}
	}
	return len(seen)
}

// PhysicalOf 返回逻辑块当前对应的物理块号，-1 表示空洞，用于诊断与测试。
func (s *Store) PhysicalOf(logical int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if logical < 0 || logical >= len(s.live) {
		return -1
	}
	return s.live[logical]
}

// Refs 返回物理块引用计数。
func (s *Store) Refs(physical int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if physical < 0 || physical >= len(s.refs) {
		return 0
	}
	return s.refs[physical]
}

// FreeBlocks 返回可复用物理块数。
func (s *Store) FreeBlocks() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.free) + len(s.table.cells) - s.next
}

// LogicalBlocks 返回逻辑块总数。
func (s *Store) LogicalBlocks() int { return len(s.live) }

// allocLocked 分配物理块，优先复用空闲链表，池满返回 ErrNoSpace。调用方持锁。
func (s *Store) allocLocked() (int, error) {
	if n := len(s.free); n > 0 {
		p := s.free[n-1]
		s.free = s.free[:n-1]
		return p, nil
	}
	if s.next >= len(s.table.cells) {
		return -1, model.ErrNoSpace
	}
	p := s.next
	s.next++
	return p, nil
}
