// Package audit 记录元数据变更并做一致性核对。
//
// 包内提供两层能力：
//
//   - Log 是并发安全的审计日志门面。零值 &Log{} 或 New() 是纯内存日志，
//     保留题面骨架的 Append/Gaps/Count 语义：Append 由调用方显式给序号，
//     要求严格递增，跳跃允许但会被 Gaps 计为断点。
//   - Record 是生产写入路径：序号在 Log 的同一把锁内分配并追加，
//     并发写入时序号必然连续、计数与内容一致，不存在断点或丢失。
//
// 通过 Open 可把 Log 接到分段文件存储（store.go）：每条记录是带 CRC32
// 校验的定长帧，单次追加 O(1)，与日志总大小无关；活跃段按字节轮转，
// 封存段后台 gzip 压缩；打开时扫描重放并截断撕裂尾帧；磁盘总占用受
// Options.MaxBytes（默认 2GiB）约束。
package audit

import (
	"errors"
	"sync"

	"gofs/internal/model"
)

// ErrClosed 表示日志已 Close 后仍被写入。
var ErrClosed = errors.New("audit: 日志已关闭")

// Op 是一次变更。
type Op struct {
	Inode int
	Kind  string
	Seq   int
}

// Log 是变更日志。所有方法均可并发调用。
//
// 零值可用（&Log{} 即纯内存日志）；也可以用 Open 打开文件持久化日志。
type Log struct {
	mu sync.Mutex

	// ops 按追加顺序保存全部记录，是 Gaps/All 的顺序来源；
	// 文件模式下它同时充当进程内回溯索引（BySeq/Trace 直接命中）。
	ops []Op

	// 索引，均在 mu 保护下惰性初始化与更新。
	bySeq     map[int]Op    // 序号 -> 记录
	counts    map[int]int   // inode -> 变更次数
	inodeSeqs map[int][]int // inode -> 该 inode 的序号（按追加顺序）

	// seqAlloc 是 Record 路径下一个待分配序号，从 1 开始；
	// Open 恢复时取 meta 水位与磁盘最大序号的较大值。
	seqAlloc int

	// closed 标记 Close 已完成。
	closed bool

	// st 非 nil 时为文件持久化后端；nil 表示纯内存日志。
	st *store
}

// New 创建一个已初始化索引的纯内存日志。
func New() *Log {
	return &Log{seqAlloc: 1}
}

// Append 追加一条记录，保留骨架语义：
//   - Inode<0 或 Seq<=0 拒绝；
//   - 序号必须严格大于上一条记录的序号，否则拒绝（返回 false）；
//   - 允许跳跃序号，跳跃处由 Gaps 计为断点；
//   - 文件模式下同时把帧写入分段存储，落盘失败同样返回 false 且不改内存。
//
// 并发场景下若序号由调用方各自分配，应改用 Record 由日志统一分配序号，
// 否则“外部取号 + 本方法校验”之间仍可能出现顺序倒置而被拒绝。
func (l *Log) Append(o Op) bool {
	if o.Inode < 0 || o.Seq <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	if n := len(l.ops); n > 0 && o.Seq <= l.ops[n-1].Seq {
		return false
	}
	if l.st != nil {
		if err := l.st.append(o); err != nil {
			return false
		}
	}
	l.indexLocked(o)
	l.ops = append(l.ops, o)
	// 让之后的 Record 不会复用显式序号。
	if o.Seq >= l.seqAlloc {
		l.seqAlloc = o.Seq + 1
	}
	return true
}

// Record 是并发安全的生产写入路径：在临界区内分配下一个连续序号，
// 写入索引（与文件后端）并返回带 Seq 的记录。
//
// 只要所有写入都经过 Record，序号空间就是 1..N 严格连续：
// Gaps()==0、Missing() 为空、Count 与实际条数一致。
func (l *Log) Record(inode int, kind string) (Op, error) {
	if inode < 0 {
		return Op{}, model.ErrBadOption
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return Op{}, ErrClosed
	}
	if l.seqAlloc <= 0 {
		l.seqAlloc = 1
	}
	o := Op{Inode: inode, Kind: kind, Seq: l.seqAlloc}
	if l.st != nil {
		if err := l.st.append(o); err != nil {
			return Op{}, err
		}
	}
	l.indexLocked(o)
	l.ops = append(l.ops, o)
	l.seqAlloc++
	return o, nil
}

// indexLocked 把 o 加入全部索引。调用方必须持有 l.mu。
func (l *Log) indexLocked(o Op) {
	if l.bySeq == nil {
		l.bySeq = make(map[int]Op)
		l.counts = make(map[int]int)
		l.inodeSeqs = make(map[int][]int)
	}
	l.bySeq[o.Seq] = o
	l.counts[o.Inode]++
	l.inodeSeqs[o.Inode] = append(l.inodeSeqs[o.Inode], o.Seq)
}

// Gaps 返回追加顺序中相邻序号不连续的断点数量（与骨架定义一致）。
// 经 Record 写入的日志恒为 0。
func (l *Log) Gaps() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for i := 1; i < len(l.ops); i++ {
		if l.ops[i].Seq != l.ops[i-1].Seq+1 {
			n++
		}
	}
	return n
}

// Count 返回某个 inode 的变更次数（O(1) 索引）。
func (l *Log) Count(inode int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[inode]
}

// Counts 返回全部 inode 计数的快照。
func (l *Log) Counts() map[int]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[int]int, len(l.counts))
	for ino, n := range l.counts {
		out[ino] = n
	}
	return out
}

// Len 返回记录总数。
func (l *Log) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.ops)
}

// MaxSeq 返回当前最大序号；空日志返回 0。
func (l *Log) MaxSeq() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	max := 0
	for seq := range l.bySeq {
		if seq > max {
			max = seq
		}
	}
	return max
}

// BySeq 按序号回溯单条记录。找不到时 ok=false。
func (l *Log) BySeq(seq int) (Op, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	o, ok := l.bySeq[seq]
	return o, ok
}

// Trace 按序号顺序返回某个 inode 的全部变更记录（回溯链）。
// 返回的是副本，调用方修改不影响日志。
func (l *Log) Trace(inode int) []Op {
	l.mu.Lock()
	defer l.mu.Unlock()
	seqs := l.inodeSeqs[inode]
	out := make([]Op, 0, len(seqs))
	for _, seq := range seqs {
		if o, ok := l.bySeq[seq]; ok {
			out = append(out, o)
		}
	}
	return out
}

// All 按追加顺序返回全部记录的副本。
func (l *Log) All() []Op {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Op, len(l.ops))
	copy(out, l.ops)
	return out
}

// Missing 返回序号空间 [1, MaxSeq] 内没有对应记录的序号列表（升序）。
// 这正是“按日志回溯找不到对应项”的直接度量；完整连续日志返回空切片。
func (l *Log) Missing() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	max := 0
	for seq := range l.bySeq {
		if seq > max {
			max = seq
		}
	}
	var missing []int
	for seq := 1; seq <= max; seq++ {
		if _, ok := l.bySeq[seq]; !ok {
			missing = append(missing, seq)
		}
	}
	return missing
}

// Check 一次性核对两条不变量，返回：
//   - gaps：追加顺序上的断点数（同 Gaps）；
//   - missing：[1,MaxSeq] 内缺失的序号数（同 len(Missing)）。
//
// 验收要求二者均为 0。
func (l *Log) Check() (gaps int, missing int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := 1; i < len(l.ops); i++ {
		if l.ops[i].Seq != l.ops[i-1].Seq+1 {
			gaps++
		}
	}
	max := 0
	for seq := range l.bySeq {
		if seq > max {
			max = seq
		}
	}
	for seq := 1; seq <= max; seq++ {
		if _, ok := l.bySeq[seq]; !ok {
			missing++
		}
	}
	return gaps, missing
}

// Sync 把当前活跃段落盘（fsync）。纯内存日志为空操作。
// 默认写入只进页缓存（单次 write 系统调用），需要强持久化时可在
// Open 时启用 WithDurable，或在关键节点调用 Sync。
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.st == nil {
		return nil
	}
	return l.st.syncActive()
}

// DiskUsage 返回日志目录当前占用的物理字节数（含活跃段、压缩段与
// 压缩临时文件）。后台轮转压缩完成后数字稳定；Close 会等待后台任务结束。
func (l *Log) DiskUsage() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.st == nil {
		return 0
	}
	return l.st.dirUsage()
}

// WrittenBytes 返回本进程累计写入帧的逻辑字节数（压缩前），
// 可与 DiskUsage 对照得到压缩/轮转收益。
func (l *Log) WrittenBytes() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.st == nil {
		return 0
	}
	return l.st.totalFrameBytes
}

// SegmentInfo 描述一个日志段。
type SegmentInfo struct {
	ID       int    // 段编号（从 1 开始）
	State    string // active（活跃 raw）/ raw（已封存未压缩）/ gz（已压缩）
	Bytes    int64  // 物理字节数
	Records  int    // 段内记录数（恢复/轮转时已知）
	SeqStart int    // 段内最小序号（已知时）
	SeqEnd   int    // 段内最大序号（已知时）
}

// Segments 返回全部段的快照（按编号升序）。
func (l *Log) Segments() []SegmentInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.st == nil {
		return nil
	}
	return l.st.snapshotSegments()
}

// WaitBackground 等待后台压缩/清理任务结束（主要给测试与验收工具使用）。
func (l *Log) WaitBackground() {
	l.mu.Lock()
	st := l.st
	l.mu.Unlock()
	if st != nil {
		st.waitBackground()
	}
}

// Close 刷盘并关闭日志。文件模式下会等待后台压缩与容量回收完成，
// 并写入序号水位 meta。Close 幂等。
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.st == nil {
		return nil
	}
	return l.st.close(l.seqAlloc)
}
