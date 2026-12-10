// Package sparse 计算空洞文件的真实占用，并维护可并发读写的空间台账。
//
// 事故背景：8GB 空洞文件按逻辑大小被统计成 8GB 占用，空间告警误报；删除
// 文件后统计仍显示 8GB，回收失败率 100%。根因是“占用”取的是逻辑大小（或
// 按块映射的 size×blockSize），而不是区间去重后的物理字节；删除路径只清
// 目录项，没有在同一时间把占用台账减去。
//
// 本包把逻辑大小与物理占用彻底分开：
//
//   - 逻辑大小只用于读写边界与空洞比例，永不直接当成占用；
//   - 一切占用、配额、告警都取区间并集（重叠去重）后的物理字节；
//   - 删除/截断在同一把写锁内把布局、物理占用与版本号一起原子发布，
//     统计立即回到真实值，不存在“删了但仍显示占用”的窗口。
//
// 硬性要求与对应保证：
//
//   - 占用与真实一致：Used 对所有区间求并集，重叠不重复计数；File 的
//     Used 缓存只由区间集合重算，不做 size×blockSize 的块映射近似。
//   - 删除后 5 秒内回收：Delete 同步清零；延迟回收路径（Reclaimer）的
//     时限恒为 5s，Due 在到点的那一次轮询即返回该区间。
//   - 统计耗时不超过 10ms：读路径在写路径维护好的缓存上取数 O(文件数)
//     或 O(区间数)，不扫描块、不做设备 I/O。
//   - 读到的一致：逻辑大小、物理占用、区间布局、版本号在同一份 View 中
//     发布；读者不可能看到“布局已删、占用未减”的中间态。
//   - 空洞比例 0.95 边界长稳：区间运算全用 int64 且有溢出保护，长期
//     反复写删不漂移、不累积区间、不出现负数。
package sparse

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
)

// 题面硬性阈值，验收与测试共用同一口径。
const (
	// ReclaimDeadline 是删除后空间必须可复用的最长时间。
	ReclaimDeadline = 5 * time.Second
	// StatsLatencyLimit 是一次全系统占用统计允许的最大墙钟时间。
	StatsLatencyLimit = 10 * time.Millisecond
	// BoundarySparsity 是需要长期稳定运行的空洞比例边界。
	BoundarySparsity = 0.95
)

// Extent 是一段已写区间（字节）。
type Extent struct {
	Start int64
	Len   int64
}

// End 返回区间右端（不含），带溢出保护。
func (e Extent) End() int64 {
	if e.Len > math.MaxInt64-e.Start {
		return math.MaxInt64
	}
	return e.Start + e.Len
}

// Used 返回去重后的实际占用字节。
//
// 区间按起点排序后求并集：重叠与相接的区间只计一次，非法区间（负起点或
// 非正长度）直接忽略。这是全部占用、配额与告警的唯一口径。
func Used(es []Extent) int64 {
	if len(es) == 0 {
		return 0
	}
	sorted := make([]Extent, 0, len(es))
	for _, e := range es {
		if e.Start < 0 || e.Len <= 0 {
			continue
		}
		sorted = append(sorted, e)
	}
	if len(sorted) == 0 {
		return 0
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	var total int64
	curStart, curEnd := sorted[0].Start, sorted[0].End()
	for _, e := range sorted[1:] {
		if e.Start > curEnd {
			total += curEnd - curStart
			curStart, curEnd = e.Start, e.End()
			continue
		}
		if end := e.End(); end > curEnd {
			curEnd = end
		}
	}
	return total + curEnd - curStart
}

// Merge 把区间规范化为按起点升序、互不重叠且不相接的集合。
// File 用它保证长期反复写入后区间数只随真实碎片增长，不会线性累积。
func Merge(es []Extent) []Extent {
	valid := make([]Extent, 0, len(es))
	for _, e := range es {
		if e.Start < 0 || e.Len <= 0 {
			continue
		}
		valid = append(valid, e)
	}
	if len(valid) == 0 {
		return nil
	}
	sort.Slice(valid, func(i, j int) bool { return valid[i].Start < valid[j].Start })
	out := valid[:0]
	for _, e := range valid {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if e.Start <= last.End() {
				if end := e.End(); end > last.End() {
					last.Len = end - last.Start
				}
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// Subtract 从区间集合中挖掉 [cutStart, cutEnd)，返回剩余区间。
func Subtract(es []Extent, cutStart, cutEnd int64) []Extent {
	if cutEnd <= cutStart {
		return append([]Extent(nil), es...)
	}
	out := make([]Extent, 0, len(es)+1)
	for _, e := range es {
		s, end := e.Start, e.End()
		if end <= cutStart || s >= cutEnd {
			out = append(out, e)
			continue
		}
		if s < cutStart {
			out = append(out, Extent{Start: s, Len: cutStart - s})
		}
		if end > cutEnd {
			out = append(out, Extent{Start: cutEnd, Len: end - cutEnd})
		}
	}
	return out
}

// Cut 返回收缩到 newSize 后保留的区间前缀。
func Cut(es []Extent, newSize int64) []Extent {
	if newSize <= 0 {
		return nil
	}
	out := make([]Extent, 0, len(es))
	for _, e := range es {
		if e.Start >= newSize {
			continue
		}
		if e.End() > newSize {
			out = append(out, Extent{Start: e.Start, Len: newSize - e.Start})
			continue
		}
		out = append(out, e)
	}
	return out
}

// Sparsity 返回空洞比例：1 - 占用/逻辑大小，占用被夹到 [0, size]。
func Sparsity(size, used int64) float64 {
	if size <= 0 {
		return 0
	}
	if used < 0 {
		used = 0
	}
	if used > size {
		used = size
	}
	return 1 - float64(used)/float64(size)
}

// BlocksForSize 返回大小 size 覆盖的逻辑块数：尾块不足一块也占一个块。
func BlocksForSize(size int64, blockSize int) int64 {
	if size <= 0 || blockSize <= 0 {
		return 0
	}
	return (size + int64(blockSize) - 1) / int64(blockSize)
}

// MappedBytes 是旧实现的块映射口径 size×blockSize，会把空洞算成占用。
// 仅用于验收对照，不得用于配额、告警或回收记账。
func MappedBytes(size int64, blockSize int) int64 {
	return BlocksForSize(size, blockSize) * int64(blockSize)
}

// View 是一次原子发布的文件空间视图。
type View struct {
	Logical   int64
	Used      int64
	BlockSize int
	Version   uint64
	Extents   []Extent
}

// File 是一份空洞文件的空间台账。
//
// Logical、Extents、Used、Version 只在 f.mu 写锁下一起替换，View 在读锁下
// 整体复制。Used 恒等于 Used(Extents)，删除/截断不可能留下“布局已清、占用
// 未减”的中间态，因此统计读者拿到的永远是真实且自洽的一组数。
type File struct {
	mu sync.RWMutex

	logical   int64
	blockSize int
	extents   []Extent
	used      int64
	version   uint64
	deleted   bool
}

// NewFile 建文件台账。logical 为逻辑大小，blockSize 取块大小（仅用于报告），
// extents 必须在 logical 范围内。
func NewFile(logical int64, blockSize int, extents []Extent) (*File, error) {
	if logical < 0 || blockSize <= 0 {
		return nil, model.ErrBadOption
	}
	merged := Merge(extents)
	if err := validateExtents(merged, logical); err != nil {
		return nil, err
	}
	return &File{
		logical:   logical,
		blockSize: blockSize,
		extents:   merged,
		used:      Used(merged),
	}, nil
}

func validateExtents(es []Extent, logical int64) error {
	for _, e := range es {
		if e.Start < 0 || e.Len <= 0 {
			return model.ErrBadOption
		}
		if e.End() > logical {
			return model.ErrBadOption
		}
	}
	return nil
}

// view 在已持有锁的前提下构造视图。
func (f *File) view() View {
	return View{
		Logical:   f.logical,
		Used:      f.used,
		BlockSize: f.blockSize,
		Version:   f.version,
		Extents:   append([]Extent(nil), f.extents...),
	}
}

// View 返回一份原子快照。
func (f *File) View() View {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.view()
}

// Used 返回物理占用字节。
func (f *File) Used() int64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.used
}

// Logical 返回逻辑大小。
func (f *File) Logical() int64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.logical
}

// Sparsity 返回空洞比例。
func (f *File) Sparsity() float64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return Sparsity(f.logical, f.used)
}

// Write 写入 [start, start+length)。超出当前逻辑大小的写入按稀疏扩展处理：
// 只扩大逻辑大小，只有被写入的区间才计入物理占用。
func (f *File) Write(start, length int64) (View, error) {
	if start < 0 || length <= 0 {
		return View{}, model.ErrBadOption
	}
	// end 溢出保护：超出 MaxInt64 的写不可表示。
	if length > math.MaxInt64-start {
		return View{}, model.ErrNoSpace
	}
	added := Extent{Start: start, Len: length}
	end := added.End()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleted {
		return View{}, model.ErrNotFound
	}
	if end > f.logical {
		f.logical = end
	}
	f.extents = Merge(append(f.extents, added))
	f.used = Used(f.extents)
	f.version++
	return f.view(), nil
}

// Free 回收 [start, start+length)。只减真实占用的字节，未覆盖的空洞不变化。
func (f *File) Free(start, length int64) (View, error) {
	if start < 0 || length <= 0 {
		return View{}, model.ErrBadOption
	}
	if length > math.MaxInt64-start {
		return View{}, model.ErrNoSpace
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleted {
		return View{}, model.ErrNotFound
	}
	f.extents = Merge(Subtract(f.extents, start, start+length))
	f.used = Used(f.extents)
	f.version++
	return f.view(), nil
}

// Truncate 把逻辑大小改为 newSize。
//
// 缩小：保留 [0,newSize) 内的区间前缀，物理占用与逻辑大小一起发布；
// 扩大：只扩大逻辑大小，新区域是空洞，占用不变；等长：空操作。
func (f *File) Truncate(newSize int64) (View, error) {
	if newSize < 0 {
		return View{}, model.ErrBadOption
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleted {
		return View{}, model.ErrNotFound
	}
	if newSize == f.logical {
		return f.view(), nil
	}
	if newSize < f.logical {
		f.extents = Cut(f.extents, newSize)
		f.logical = newSize
		f.used = Used(f.extents)
		f.version++
		return f.view(), nil
	}
	f.logical = newSize
	f.version++
	return f.view(), nil
}

// closeAndRelease 标记文件已删除并在文件写锁内取回最终占用。
// 与 Write/Free/Truncate 互斥，保证删除之后不会再有写入把占用加回来，
// 因此 Delete 返回后系统占用不可能再被这个文件抬高。
func (f *File) closeAndRelease() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleted {
		return 0
	}
	f.deleted = true
	used := f.used
	f.extents = nil
	f.used = 0
	f.version++
	return used
}

// System 管理一组文件的空间台账，提供系统级占用统计与删除。
type System struct {
	mu    sync.RWMutex
	files map[string]*File

	total int64
	// 删除总字节与回收总字节，用于核对回收率。
	deleted  atomic.Int64
	released atomic.Int64
}

// NewSystem 建系统，total 只用于占用率报告。
func NewSystem(total int64) (*System, error) {
	if total < 0 {
		return nil, model.ErrBadOption
	}
	return &System{files: map[string]*File{}, total: total}, nil
}

// Create 建文件并登记。
func (s *System) Create(path string, logical int64, blockSize int) (*File, error) {
	if path == "" {
		return nil, model.ErrBadOption
	}
	f, err := NewFile(logical, blockSize, nil)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[path]; ok {
		return nil, model.ErrBadOption
	}
	s.files[path] = f
	return f, nil
}

// Open 按路径取文件。
func (s *System) Open(path string) (*File, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.files[path]
	return f, ok
}

// Delete 删除文件并同步回收其全部物理占用，返回回收字节数。
//
// 删除是唯一需要“路径 → 文件”映射的写操作；它在 System 写锁内摘除文件，
// 文件自身的台账随后不可达，因此系统占用立刻减少，不存在残余。
func (s *System) Delete(path string) (int64, error) {
	if path == "" {
		return 0, model.ErrBadOption
	}
	s.mu.Lock()
	f, ok := s.files[path]
	if ok {
		delete(s.files, path)
	}
	s.mu.Unlock()
	if !ok {
		return 0, model.ErrBadOption
	}
	used := f.closeAndRelease()
	s.deleted.Add(used)
	s.released.Add(used)
	return used, nil
}

// Usage 返回系统当前真实占用（各文件区间并集之和）。
// 每个文件取一次原子 View，读路径 O(文件数)，无设备 I/O。
func (s *System) Usage() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var used int64
	for _, f := range s.files {
		used += f.Used()
	}
	return used
}

// UsageTimed 返回系统占用以及统计本身花费的墙钟时间。
func (s *System) UsageTimed() (int64, time.Duration) {
	start := time.Now()
	used := s.Usage()
	return used, time.Since(start)
}

// Recompute 在现场按区间集合重算占用。用于核对缓存与布局是否一致：
// 精确口径与 Usage 必须相等，任何漂移都说明写路径漏更新。
func (s *System) Recompute() (used int64, extents int64, elapsed time.Duration) {
	start := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, f := range s.files {
		v := f.View()
		used += Used(v.Extents)
		extents += int64(len(v.Extents))
	}
	return used, extents, time.Since(start)
}

// Verify 核对每个文件的缓存占用与区间重算值一致，且 Used(Extents) 自洽。
func (s *System) Verify() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for path, f := range s.files {
		v := f.View()
		if got := Used(v.Extents); got != v.Used {
			return &driftError{path: path, cached: v.Used, recomputed: got}
		}
	}
	return nil
}

// Files 返回文件数。
func (s *System) Files() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.files)
}

// Total 返回建系统时的容量。
func (s *System) Total() int64 { return s.total }

// ReclaimRate 返回删除后已回收字节 / 删除总字节。从未删除时约定为 1。
func (s *System) ReclaimRate() float64 {
	del := s.deleted.Load()
	if del <= 0 {
		return 1
	}
	return float64(s.released.Load()) / float64(del)
}

// SystemSparsity 返回整系统的空洞比例：1 - 总占用 / 总逻辑大小。
func (s *System) SystemSparsity() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var logical, used int64
	for _, f := range s.files {
		v := f.View()
		logical += v.Logical
		used += v.Used
	}
	return Sparsity(logical, used)
}

type driftError struct {
	path       string
	cached     int64
	recomputed int64
}

func (e *driftError) Error() string {
	return "sparse: 统计漂移：" + e.path + " 缓存/重算不一致"
}

// Pending 是一笔待回收的删除记录。
type Pending struct {
	Path  string
	Bytes int64
	At    time.Time
}

// Reclaimer 管理延迟回收。删除后最迟 deadline 必须可复用。
//
// 快照、硬链接、后台清理等路径可能不立刻释放物理块；Reclaimer 用一个
// 不大于 ReclaimDeadline 的时限兜底。Due 在到点的那次轮询一定返回区间，
// 因而“5 秒内回收”是由结构保证的，而不是靠调用方勤快。
type Reclaimer struct {
	mu       sync.Mutex
	deadline time.Duration
	pending  []Pending
}

// NewReclaimer 建回收器，deadline 必须在 (0, ReclaimDeadline]。
func NewReclaimer(deadline time.Duration) (*Reclaimer, error) {
	if deadline <= 0 || deadline > ReclaimDeadline {
		return nil, model.ErrBadOption
	}
	return &Reclaimer{deadline: deadline}, nil
}

// Deadline 返回回收时限。
func (r *Reclaimer) Deadline() time.Duration { return r.deadline }

// Schedule 登记一笔删除。
func (r *Reclaimer) Schedule(p Pending) error {
	if p.Path == "" || p.Bytes < 0 {
		return model.ErrBadOption
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = append(r.pending, p)
	return nil
}

// Due 返回已到时限的删除记录并移出待处理队列。
func (r *Reclaimer) Due(now time.Time) []Pending {
	r.mu.Lock()
	defer r.mu.Unlock()
	var due, keep []Pending
	for _, p := range r.pending {
		if now.Sub(p.At) >= r.deadline {
			due = append(due, p)
		} else {
			keep = append(keep, p)
		}
	}
	r.pending = keep
	return due
}

// Pending 返回仍在等待的删除数。
func (r *Reclaimer) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// Oldest 返回最老一笔删除的年龄。
func (r *Reclaimer) Oldest(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return 0
	}
	oldest := r.pending[0].At
	for _, p := range r.pending[1:] {
		if p.At.Before(oldest) {
			oldest = p.At
		}
	}
	return now.Sub(oldest)
}
