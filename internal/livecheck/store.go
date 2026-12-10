// Package livecheck 在业务写入进行中做一致性检查。
//
// 设计要点：
//   - 元数据按 inode / 目录项哈希分片，每个分片一把读写锁；写提交只锁与本次
//     事务相关的分片，持锁时间与分片规模成正比而非全盘规模。
//   - 每次逻辑操作（建文件、链接、删除、改名）是一个事务：inode 记录与目录项
//     在同一临界区内一起生效，且所属分片的版本号统一推进。因此任何时刻读到的
//     单条 inode 记录（Refs、DirCount）都是自洽的，不存在“目录项建好但引用计数
//     还没加”的中间态。
//   - DirCount 由提交时根据实际目录项增删推导，不是调用方填的，检查器只做对比。
//   - 检查器不建全量快照，索引用“发布代”结构：每次扫描先取当前代增量，再在
//     读锁下补一次全量，重试有限次即可得到一份自洽的索引。
//   - 悬空目录项、丢失引用、孤立 inode 这类跨记录结论都要经过带版本复核，
//     复核期间相关记录被并发提交改写就放弃，不把时序缝隙当不一致。
package livecheck

import (
	"sort"
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

const (
	shardBits  = 10
	shardCount = 1 << shardBits
	shardMask  = shardCount - 1
)

// inodeRec 是 inode 的元数据记录。Ver 是最后一次提交的事务序号。
type inodeRec struct {
	ID       int
	Refs     int // 存储的引用计数（被检查的一方）
	DirCount int // 由目录项增删推导出的引用数（基准）
	InUse    bool
	Ver      uint64
}

// entryRec 是目录项记录。Path 为全路径。
type entryRec struct {
	Path  string
	Inode int
	Ver   uint64
}

type inodeShard struct {
	mu  sync.RWMutex
	m   map[int]inodeRec
	gen uint64
}

type entryShard struct {
	mu  sync.RWMutex
	m   map[string]entryRec
	gen uint64
}

// Store 是分片、事务化的元数据存储。所有写提交由 wmu 串行化；读路径不加该锁。
type Store struct {
	inodes  [shardCount]inodeShard
	entries [shardCount]entryShard
	wmu     sync.Mutex
	seq     atomic.Uint64
}

// New 建存储。
func New() *Store {
	s := &Store{}
	for i := range s.inodes {
		s.inodes[i].m = map[int]inodeRec{}
	}
	for i := range s.entries {
		s.entries[i].m = map[string]entryRec{}
	}
	return s
}

// Gen 返回最后一次提交的事务序号。
func (s *Store) Gen() uint64 { return s.seq.Load() }

// pathShard 用 FNV-1a 把路径散到分片。
func pathShard(p string) int {
	h := uint32(2166136261)
	for i := 0; i < len(p); i++ {
		h ^= uint32(p[i])
		h *= 16777619
	}
	return int(h & shardMask)
}

// Txn 是一次元数据事务。事务内的所有修改在 Commit 时原子生效。
type Txn struct {
	s      *Store
	inodes map[int]inodeState
	puts   map[string]int
	dels   map[string]struct{}
	open   bool
}

type inodeState struct {
	refs  int
	inUse bool
}

// Begin 开始事务。
func (s *Store) Begin() *Txn {
	return &Txn{
		s:      s,
		inodes: map[int]inodeState{},
		puts:   map[string]int{},
		dels:   map[string]struct{}{},
		open:   true,
	}
}

// SetInode 设置 inode 的存储引用计数与在用状态。DirCount 不由调用方提供。
func (t *Txn) SetInode(id, refs int, inUse bool) error {
	if !t.open || id < 0 || refs < 0 {
		return model.ErrBadOption
	}
	t.inodes[id] = inodeState{refs: refs, inUse: inUse}
	return nil
}

// PutEntry 建目录项。
func (t *Txn) PutEntry(path string, ino int) error {
	if !t.open || path == "" || ino < 0 {
		return model.ErrBadOption
	}
	t.puts[path] = ino
	return nil
}

// DeleteEntry 删目录项。
func (t *Txn) DeleteEntry(path string) error {
	if !t.open || path == "" {
		return model.ErrBadOption
	}
	t.dels[path] = struct{}{}
	return nil
}

// Abort 丢弃事务。
func (t *Txn) Abort() { t.open = false }

// Commit 原子提交，返回 nil 表示已生效。空事务不推进版本号。
func (t *Txn) Commit() error {
	if !t.open {
		return model.ErrInUse
	}
	t.open = false
	s := t.s
	s.wmu.Lock()
	defer s.wmu.Unlock()

	if len(t.inodes) == 0 && len(t.puts) == 0 && len(t.dels) == 0 {
		return nil
	}

	// wmu 已排除其他提交者，此时读到的目录项在本次提交内不会再变。
	oldIno := make(map[string]int, len(t.puts)+len(t.dels))
	for p := range t.puts {
		if ino, ok := s.getEntry(p); ok {
			oldIno[p] = ino
		}
	}
	for p := range t.dels {
		if ino, ok := s.getEntry(p); ok {
			oldIno[p] = ino
		}
	}

	// 推导每个 inode 的目录项计数变化。
	delta := map[int]int{}
	for p, ino := range t.puts {
		if old, ok := oldIno[p]; ok {
			if old != ino {
				delta[old]--
				delta[ino]++
			}
		} else {
			delta[ino]++
		}
	}
	for p := range t.dels {
		if old, ok := oldIno[p]; ok {
			delta[old]--
		}
	}

	touched := map[int]struct{}{}
	for id := range t.inodes {
		touched[id] = struct{}{}
	}
	for id := range delta {
		touched[id] = struct{}{}
	}

	inodeIdx := make([]int, 0, len(touched))
	for id := range touched {
		inodeIdx = append(inodeIdx, id&shardMask)
	}
	entryIdx := make([]int, 0, len(t.puts)+len(t.dels))
	for p := range t.puts {
		entryIdx = append(entryIdx, pathShard(p))
	}
	for p := range t.dels {
		entryIdx = append(entryIdx, pathShard(p))
	}
	inodeIdx = dedupeInts(inodeIdx)
	entryIdx = dedupeInts(entryIdx)

	seq := s.seq.Add(1)

	// 固定加锁顺序：inode 分片、目录分片，各自按编号升序。检查器每次只持一把，
	// 不会与提交形成环。
	for _, i := range inodeIdx {
		s.inodes[i].mu.Lock()
	}
	for _, i := range entryIdx {
		s.entries[i].mu.Lock()
	}

	// 先落调用方显式设置的 inode 记录。
	for id, st := range t.inodes {
		s.inodes[id&shardMask].m[id] = inodeRec{
			ID: id, Refs: st.refs, DirCount: s.dirCountLocked(id), InUse: st.inUse, Ver: seq,
		}
	}
	// 计数变化落到对应记录；不存在的 inode 不凭空创建，保持“悬空”可见。
	for id, d := range delta {
		if _, has := s.inodes[id&shardMask].m[id]; !has {
			continue
		}
		rec := s.inodes[id&shardMask].m[id]
		rec.DirCount += d
		if rec.DirCount < 0 {
			rec.DirCount = 0 // 负值同样是不一致，但记录本身保持可比较
		}
		rec.Ver = seq
		s.inodes[id&shardMask].m[id] = rec
	}
	// 其余被触碰但不带计数的 inode 也要推进版本，供复核识别并发提交。
	for id := range touched {
		_, explicit := t.inodes[id]
		_, hasDelta := delta[id]
		if explicit || hasDelta {
			continue
		}
		rec := s.inodes[id&shardMask].m[id]
		rec.Ver = seq
		s.inodes[id&shardMask].m[id] = rec
	}

	for p, ino := range t.puts {
		s.entries[pathShard(p)].m[p] = entryRec{Path: p, Inode: ino, Ver: seq}
	}
	for p := range t.dels {
		delete(s.entries[pathShard(p)].m, p)
	}

	for _, i := range inodeIdx {
		s.inodes[i].gen = seq
	}
	for _, i := range entryIdx {
		s.entries[i].gen = seq
	}

	for i := len(entryIdx) - 1; i >= 0; i-- {
		s.entries[entryIdx[i]].mu.Unlock()
	}
	for i := len(inodeIdx) - 1; i >= 0; i-- {
		s.inodes[inodeIdx[i]].mu.Unlock()
	}
	return nil
}

// dirCountLocked 在已持锁的 inode 分片上取现有推导计数，用于显式建记录时继承。
func (s *Store) dirCountLocked(id int) int {
	if rec, ok := s.inodes[id&shardMask].m[id]; ok {
		return rec.DirCount
	}
	return 0
}

// SetInode 是单记录事务的便捷写法。
func (s *Store) SetInode(id, refs int, inUse bool) error {
	t := s.Begin()
	if err := t.SetInode(id, refs, inUse); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// PutEntry 是单记录事务的便捷写法。
func (s *Store) PutEntry(path string, ino int) error {
	t := s.Begin()
	if err := t.PutEntry(path, ino); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// DeleteEntry 是单记录事务的便捷写法。
func (s *Store) DeleteEntry(path string) error {
	t := s.Begin()
	if err := t.DeleteEntry(path); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

func (s *Store) getEntry(p string) (int, bool) {
	sh := &s.entries[pathShard(p)]
	sh.mu.RLock()
	rec, ok := sh.m[p]
	sh.mu.RUnlock()
	if !ok {
		return 0, false
	}
	return rec.Inode, true
}

func (s *Store) getEntryRec(p string) (entryRec, bool) {
	sh := &s.entries[pathShard(p)]
	sh.mu.RLock()
	rec, ok := sh.m[p]
	sh.mu.RUnlock()
	return rec, ok
}

func (s *Store) getInode(id int) (inodeRec, bool) {
	sh := &s.inodes[id&shardMask]
	sh.mu.RLock()
	rec, ok := sh.m[id]
	sh.mu.RUnlock()
	return rec, ok
}

// scanInodes 流式遍历全部 inode 记录：每次只拷一个分片，随后释放读锁。
func (s *Store) scanInodes(fn func(inodeRec)) {
	buf := make([]inodeRec, 0, 1024)
	for i := range s.inodes {
		sh := &s.inodes[i]
		buf = buf[:0]
		sh.mu.RLock()
		for _, rec := range sh.m {
			buf = append(buf, rec)
		}
		sh.mu.RUnlock()
		for _, rec := range buf {
			fn(rec)
		}
	}
}

// scanEntries 流式遍历全部目录项记录。
func (s *Store) scanEntries(fn func(entryRec)) {
	buf := make([]entryRec, 0, 1024)
	for i := range s.entries {
		sh := &s.entries[i]
		buf = buf[:0]
		sh.mu.RLock()
		for _, rec := range sh.m {
			buf = append(buf, rec)
		}
		sh.mu.RUnlock()
		for _, rec := range buf {
			fn(rec)
		}
	}
}

func dedupeInts(xs []int) []int {
	sort.Ints(xs)
	out := xs[:0]
	prev := -1
	for _, x := range xs {
		if x == prev {
			continue
		}
		out = append(out, x)
		prev = x
	}
	return out
}
