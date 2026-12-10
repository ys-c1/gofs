// Package crashreplay 实现断电后的快速日志回放与一致性恢复。
//
// 设计要点对应恢复目标：
//   - 并行回放 + 按块折叠（同一块只落最终版本）+ 检查点裁剪，把回放压到秒级；
//   - 扫描折叠完成即对外提供读：旧块读设备、新块读内存快照，后台再落盘，
//     回放期间读失败率可趋近 0；
//   - commit 记录保证事务原子性，未提交事务整体丢弃，目录项与数据同进同退；
//   - 每帧 CRC、每块校验、文件摘要，撕裂尾与坏帧可识别；
//   - 分段日志 + 检查点整段裁剪 + 流式扫描，日志累计到 GB 级内存也不膨胀；
//   - 回放按块确定性分片、redo 幂等，多轮断电结果可复现。
package crashreplay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
)

// 记录类型。
const (
	RecData    = 1 // 数据/元数据块 redo
	RecCommit  = 2 // 事务提交标记
	RecCheckpt = 3 // 检查点标记：此前记录均已落盘
)

// BlockSize 是块的固定字节数，与块设备约定一致。
const BlockSize = 64

var (
	errTorn     = errors.New("日志帧不完整（撕裂尾）")
	errCRC      = errors.New("日志帧校验失败")
	errOrder    = errors.New("日志序号倒序")
	errNoCommit = errors.New("事务缺少提交记录")
)

// ---------------------------------------------------------------------------
// 帧编码：[magic(4)][len(4)][payload][crc(4)]，payload 为 Record 的二进制。
// ---------------------------------------------------------------------------

const frameMagic uint32 = 0x474f4653 // "GOFS"

// Record 是一条 redo 记录。
type Record struct {
	LSN   int
	Type  int
	Txn   int
	Block int
	Data  []byte
}

func encodeRecord(r Record) []byte {
	buf := make([]byte, 20+len(r.Data))
	binary.BigEndian.PutUint32(buf[0:4], uint32(r.LSN))
	binary.BigEndian.PutUint32(buf[4:8], uint32(r.Type))
	binary.BigEndian.PutUint32(buf[8:12], uint32(r.Txn))
	binary.BigEndian.PutUint32(buf[12:16], uint32(r.Block))
	binary.BigEndian.PutUint32(buf[16:20], uint32(len(r.Data)))
	copy(buf[20:], r.Data)
	return buf
}

func decodeRecord(p []byte) (Record, error) {
	if len(p) < 20 {
		return Record{}, errTorn
	}
	n := int(binary.BigEndian.Uint32(p[16:20]))
	if 20+n != len(p) {
		return Record{}, errTorn
	}
	r := Record{
		LSN:   int(binary.BigEndian.Uint32(p[0:4])),
		Type:  int(binary.BigEndian.Uint32(p[4:8])),
		Txn:   int(binary.BigEndian.Uint32(p[8:12])),
		Block: int(binary.BigEndian.Uint32(p[12:16])),
	}
	if n > 0 {
		r.Data = append([]byte(nil), p[20:]...)
	}
	return r, nil
}

// ---------------------------------------------------------------------------
// 分段日志：段是追加写的字节容器，整段落在检查点之前即可删除。
// ---------------------------------------------------------------------------

// Segment 是一段日志。
type Segment struct {
	ID       int
	FirstLSN int
	raw      []byte
}

// WAL 是分段 redo 日志（内存实现，接口与磁盘文件同构）。
type WAL struct {
	mu      sync.Mutex
	segs    []*Segment
	cur     *Segment
	segSize int
	nextID  int
}

// NewWAL 建日志，段达到 segSize 字节即滚动。
func NewWAL(segSize int) *WalHandle {
	if segSize <= 0 {
		segSize = 1 << 20
	}
	w := &WalHandle{w: &WAL{segSize: segSize}}
	return w
}

// WalHandle 把 WAL 的互斥对外收敛到一个类型上。
type WalHandle struct{ w *WAL }

func (h *WalHandle) appendFrame(r Record) error {
	payload := encodeRecord(r)
	frame := make([]byte, 12+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], frameMagic)
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:8+len(payload)], payload)
	binary.BigEndian.PutUint32(frame[8+len(payload):], crc32.ChecksumIEEE(payload))

	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if h.w.cur == nil || len(h.w.cur.raw)+len(frame) > h.w.segSize {
		h.w.cur = &Segment{ID: h.w.nextID, FirstLSN: r.LSN}
		h.w.nextID++
		h.w.segs = append(h.w.segs, h.w.cur)
	}
	h.w.cur.raw = append(h.w.cur.raw, frame...)
	return nil
}

// Append 追加一条数据块记录。
func (h *WalHandle) Append(txn, block int, data []byte, lsn int) error {
	if block < 0 || len(data) == 0 || lsn <= 0 {
		return model.ErrBadOption
	}
	return h.appendFrame(Record{LSN: lsn, Type: RecData, Txn: txn, Block: block, Data: data})
}

// Commit 写事务提交标记。
func (h *WalHandle) Commit(txn, lsn int) error {
	if txn < 0 || lsn <= 0 {
		return model.ErrBadOption
	}
	return h.appendFrame(Record{LSN: lsn, Type: RecCommit, Txn: txn})
}

// Checkpoint 写检查点标记。
func (h *WalHandle) Checkpoint(lsn int) error {
	if lsn < 0 {
		return model.ErrBadOption
	}
	return h.appendFrame(Record{LSN: lsn, Type: RecCheckpt})
}

// Segments 返回当前段的快照（测试与裁剪用）。
func (h *WalHandle) Segments() []Segment {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	out := make([]Segment, len(h.w.segs))
	for i, s := range h.w.segs {
		out[i] = *s
	}
	return out
}

// Bytes 返回日志总字节数。
func (h *WalHandle) Bytes() int {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	n := 0
	for _, s := range h.w.segs {
		n += len(s.raw)
	}
	return n
}

// TruncateBefore 丢弃首 LSN 小于等于 checkpoint 的整段（检查点裁剪）。
// 只裁整段：含检查点之后记录的段保留，保证不漏数据。
func (h *WalHandle) TruncateBefore(checkpoint int) int {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	keep := 0
	for keep < len(h.w.segs) {
		s := h.w.segs[keep]
		// 段内可能有多个 LSN；用最后一帧的 LSN 判断整段是否都已过检查点。
		if lastLSN(s.raw) <= checkpoint {
			keep++
			continue
		}
		break
	}
	h.w.segs = h.w.segs[keep:]
	return keep
}

// lastLSN 解析段内最后一帧的 LSN，段为空返回 0。
func lastLSN(raw []byte) int {
	lsn := 0
	for off := 0; off+12 <= len(raw); {
		plen := int(binary.BigEndian.Uint32(raw[off+4 : off+8]))
		if off+12+plen > len(raw) {
			break
		}
		if r, err := decodeRecord(raw[off+8 : off+8+plen]); err == nil {
			lsn = r.LSN
		}
		off += 12 + plen
	}
	return lsn
}

// ScanStats 是流式扫描的计数。
type ScanStats struct {
	Frames      int // 有效帧数
	DataRecords int // 数据块记录数（折叠前）
	Committed   int // 已提交事务数
	Uncommitted int // 未提交而丢弃的事务数
	TornTail    bool
	BadCRC      bool
	MaxLSN      int
}

// Scan 流式扫描全部分段，对每一帧有效记录回调 fn；不把整份日志载入内存。
// 遇到撕裂尾停止（断电常态），遇到 CRC 损坏返回错误。
func (h *WalHandle) Scan(fn func(Record)) (ScanStats, error) {
	h.w.mu.Lock()
	segs := make([]*Segment, len(h.w.segs))
	copy(segs, h.w.segs)
	h.w.mu.Unlock()

	var st ScanStats
	for _, s := range segs {
		raw := s.raw
		// LSN 检查只在段内、只查倒退（复用/乱序的 LSN 是损坏信号）。
		// 相邻帧不要求 +1：commit、checkpoint 与数据帧共享 LSN 空间，
		// 断号本身由提交标记与事务原子性兜底，不在这里判定。
		// 段之间的间隙来自检查点整段裁剪，属正常，因此每段重置。
		prevLSN := 0
		for off := 0; off < len(raw); {
			if off+12 > len(raw) {
				st.TornTail = true
				return st, nil
			}
			if binary.BigEndian.Uint32(raw[off:off+4]) != frameMagic {
				st.TornTail = true
				return st, nil
			}
			plen := int(binary.BigEndian.Uint32(raw[off+4 : off+8]))
			if plen <= 0 || off+12+plen > len(raw) {
				st.TornTail = true
				return st, nil
			}
			payload := raw[off+8 : off+8+plen]
			if crc32.ChecksumIEEE(payload) != binary.BigEndian.Uint32(raw[off+8+plen:off+12+plen]) {
				st.BadCRC = true
				return st, errCRC
			}
			r, err := decodeRecord(payload)
			if err != nil {
				st.TornTail = true
				return st, nil
			}
			if r.LSN < prevLSN {
				return st, errOrder
			}
			prevLSN = r.LSN
			st.Frames++
			if r.LSN > st.MaxLSN {
				st.MaxLSN = r.LSN
			}
			fn(r)
			off += 12 + plen
		}
	}
	return st, nil
}

// ---------------------------------------------------------------------------
// 折叠：只保留每个已提交事务中每块的最终版本，未提交事务整体丢弃。
// ---------------------------------------------------------------------------

// Fold 扫描并折叠日志。checkpoint 之前的记录跳过。
// 返回块号 -> 最终数据，内存占用只与脏块数有关，与日志总字节无关。
func Fold(h *WalHandle, checkpoint int) (map[int][]byte, ScanStats, error) {
	if checkpoint < 0 {
		return nil, ScanStats{}, model.ErrBadOption
	}
	txns := map[int]map[int][]byte{} // txn -> block -> 最新数据
	committed := map[int]bool{}
	var dataRecords int
	st, err := h.Scan(func(r Record) {
		if r.LSN <= checkpoint {
			return
		}
		switch r.Type {
		case RecData:
			dataRecords++
			bm := txns[r.Txn]
			if bm == nil {
				bm = map[int][]byte{}
				txns[r.Txn] = bm
			}
			bm[r.Block] = append([]byte(nil), r.Data...)
		case RecCommit:
			committed[r.Txn] = true
		case RecCheckpt:
			// 检查点标记不参与回放。
		}
	})
	if err != nil {
		return nil, st, err
	}
	final := map[int][]byte{}
	// 按事务号排序处理，保证多事务改同一块时顺序确定、结果可复现。
	txnIDs := make([]int, 0, len(txns))
	for t := range txns {
		txnIDs = append(txnIDs, t)
	}
	for i := 1; i < len(txnIDs); i++ {
		for j := i; j > 0 && txnIDs[j-1] > txnIDs[j]; j-- {
			txnIDs[j-1], txnIDs[j] = txnIDs[j], txnIDs[j-1]
		}
	}
	for _, t := range txnIDs {
		if !committed[t] {
			st.Uncommitted++
			continue
		}
		st.Committed++
		for b, d := range txns[t] {
			final[b] = d
		}
	}
	st.DataRecords = dataRecords
	return final, st, nil
}

// ---------------------------------------------------------------------------
// 慢设备模拟：每块读写有成本，并行度直接决定墙钟耗时，测试可据此加速。
// ---------------------------------------------------------------------------

// Device 是回放目标设备。
type Device interface {
	Read(bno int) ([]byte, error)
	Write(bno int, data []byte) error
}

// SlowMem 是带每块成本的内存设备，成本由 Clock 计量。
type SlowMem struct {
	mu      sync.Mutex
	data    [][]byte
	opCost  time.Duration
	clock   Clock
	written int64
}

// Clock 抽象时间，测试可用假时钟加速。
type Clock interface {
	Sleep(d time.Duration)
	Now() time.Time
}

type realClock struct{}

func (realClock) Sleep(d time.Duration) { time.Sleep(d) }
func (realClock) Now() time.Time        { return time.Now() }

// NewSlowMem 建设备，blocks 块，每次读写消耗 cost。
func NewSlowMem(blocks int, cost time.Duration, c Clock) *SlowMem {
	if c == nil {
		c = realClock{}
	}
	return &SlowMem{data: make([][]byte, blocks), opCost: cost, clock: c}
}

// Read 读一块，计入设备成本。
func (m *SlowMem) Read(bno int) ([]byte, error) {
	if bno < 0 || bno >= len(m.data) {
		return nil, model.ErrBadOption
	}
	m.clock.Sleep(m.opCost)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data[bno] == nil {
		return nil, model.ErrNotFound
	}
	return append([]byte(nil), m.data[bno]...), nil
}

// Write 写一块，计入设备成本。
func (m *SlowMem) Write(bno int, data []byte) error {
	if bno < 0 || bno >= len(m.data) || len(data) != BlockSize {
		return model.ErrBadOption
	}
	m.clock.Sleep(m.opCost)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[bno] = append([]byte(nil), data...)
	atomic.AddInt64(&m.written, 1)
	return nil
}

// Written 返回累计写块数。
func (m *SlowMem) Written() int64 { return atomic.LoadInt64(&m.written) }

// ---------------------------------------------------------------------------
// 恢复引擎：扫描折叠后立即对外可读，后台并行落盘。
// ---------------------------------------------------------------------------

// Config 是恢复参数。
type Config struct {
	Workers    int           // 并行度，默认 GOMAXPROCS
	Deadline   time.Duration // 回放截止时间，超时返回 ErrTimeout；0 表示不限
	Checkpoint int           // 已知检查点 LSN
}

// Stats 是恢复统计。
type Stats struct {
	ReplayBlocks  int // 折叠后需落盘的块数
	RawRecords    int // 折叠前数据记录数
	ScannedFrames int
	CommittedTxn  int
	DroppedTxn    int
	WriteCalls    int64
	Elapsed       time.Duration
	ReadsOK       int64
	ReadsFailed   int64
	TornTail      bool
}

// ErrTimeout 表示回放超过截止时间。
var ErrTimeout = errors.New("回放超过截止时间")

// Engine 是一次恢复的句柄。
type Engine struct {
	dev      Device
	pending  map[int][]byte // 折叠快照，不可变，读路径无锁访问
	workers  int
	deadline time.Duration
	clock    Clock
	start    time.Time

	applied  atomic.Bool
	wg       sync.WaitGroup
	errMu    sync.Mutex
	applyErr error

	readsOK     atomic.Int64
	readsFailed atomic.Int64
	writeCalls  atomic.Int64

	stats Stats
}

// Recover 启动恢复：先流式扫描+折叠（同步、快速），随后后台并行落盘。
// 返回引擎时读路径已可用；调用 WaitApplied 等待落盘结束。
func Recover(h *WalHandle, dev Device, cfg Config) (*Engine, error) {
	final, scan, err := Fold(h, cfg.Checkpoint)
	if err != nil {
		return nil, err
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers < 1 {
		workers = 1
	}
	e := &Engine{
		dev:      dev,
		pending:  final,
		workers:  workers,
		deadline: cfg.Deadline,
		clock:    realClock{},
		start:    time.Now(),
		stats: Stats{
			ReplayBlocks:  len(final),
			RawRecords:    scan.DataRecords,
			ScannedFrames: scan.Frames,
			CommittedTxn:  scan.Committed,
			DroppedTxn:    scan.Uncommitted,
			TornTail:      scan.TornTail,
		},
	}
	e.wg.Add(1)
	go e.applyParallel()
	return e, nil
}

// failOnce 记录首个回放错误。
func (e *Engine) failOnce(err error) {
	e.errMu.Lock()
	if e.applyErr == nil {
		e.applyErr = err
	}
	e.errMu.Unlock()
}

func (e *Engine) firstErr() error {
	e.errMu.Lock()
	defer e.errMu.Unlock()
	return e.applyErr
}

// applyParallel 按 block 对 workers 取模确定性分片，多轮断电结果一致。
func (e *Engine) applyParallel() {
	defer e.wg.Done()
	buckets := make([][]int, e.workers)
	for b := range e.pending {
		buckets[b%e.workers] = append(buckets[b%e.workers], b)
	}
	var wg sync.WaitGroup
	for _, bk := range buckets {
		bk := bk
		if len(bk) == 0 {
			continue
		}
		wg.Add(1)
		go func(blocks []int) {
			defer wg.Done()
			for _, b := range blocks {
				if e.deadline > 0 && e.clock.Now().Sub(e.start) >= e.deadline {
					e.failOnce(ErrTimeout)
					return
				}
				if err := e.dev.Write(b, e.pending[b]); err != nil {
					e.failOnce(err)
					return
				}
				e.writeCalls.Add(1)
			}
		}(bk)
	}
	wg.Wait()
	if e.firstErr() == nil {
		e.applied.Store(true)
	}
}

// ServeRead 在回放期间提供读：
//   - 已落盘或日志未改动的块直接读设备；
//   - 仍在 pending 的块返回折叠后的内存快照，不等待落盘。
//
// 扫描折叠是同步完成的，因此不存在“还不知道该块内容”的窗口。
func (e *Engine) ServeRead(bno int) ([]byte, error) {
	if e.applied.Load() {
		d, err := e.dev.Read(bno)
		e.countRead(err)
		return d, err
	}
	if d, ok := e.pending[bno]; ok {
		e.readsOK.Add(1)
		return append([]byte(nil), d...), nil
	}
	d, err := e.dev.Read(bno)
	e.countRead(err)
	return d, err
}

func (e *Engine) countRead(err error) {
	if err == nil {
		e.readsOK.Add(1)
	} else {
		e.readsFailed.Add(1)
	}
}

// WaitApplied 等待后台落盘完成并返回统计。
func (e *Engine) WaitApplied() (Stats, error) {
	e.wg.Wait()
	if err := e.firstErr(); err != nil {
		return e.snapshot(), err
	}
	return e.snapshot(), nil
}

func (e *Engine) snapshot() Stats {
	s := e.stats
	s.WriteCalls = e.writeCalls.Load()
	s.ReadsOK = e.readsOK.Load()
	s.ReadsFailed = e.readsFailed.Load()
	s.Elapsed = time.Since(e.start)
	return s
}

// ReadFailRate 返回回放期间读失败率，千分比分子（0~1000），无读请求返回 0。
func (e *Engine) ReadFailRate() float64 {
	ok, fail := e.readsOK.Load(), e.readsFailed.Load()
	total := ok + fail
	if total == 0 {
		return 0
	}
	return float64(fail) / float64(total)
}

// Applied 报告落盘是否已全部完成。
func (e *Engine) Applied() bool { return e.applied.Load() }

// ---------------------------------------------------------------------------
// 回放后一致性校验：目录项 ↔ inode ↔ 数据块 ↔ 文件摘要。
// ---------------------------------------------------------------------------

// DirEntry 是目录项的回放后视图。
type DirEntry struct {
	Name  string
	Inode int
}

// FileMeta 是文件的元数据与期望摘要。
type FileMeta struct {
	Inode  int
	Blocks []int
	Sum    uint32 // 期望的文件摘要（对各块数据顺序做 CRC）
}

// Mismatch 是一处不一致。
type Mismatch struct {
	Kind string
	Ref  string
}

// VerifyResult 是校验结果。
type VerifyResult struct {
	Mismatches    []Mismatch
	FilesChecked  int
	BlocksChecked int
}

// FileSum 按块顺序计算文件摘要。
func FileSum(dev Device, blocks []int) (uint32, error) {
	h := crc32.NewIEEE()
	for _, b := range blocks {
		d, err := dev.Read(b)
		if err != nil {
			return 0, err
		}
		if _, err := h.Write(d); err != nil {
			return 0, err
		}
	}
	return h.Sum32(), nil
}

// Verify 交叉校验目录项、inode 表与文件数据。
// liveInode 给出存活 inode 集合；entries 给出目录项；files 给出文件元数据。
func Verify(dev Device, entries []DirEntry, liveInode map[int]bool, files []FileMeta) (VerifyResult, error) {
	res := VerifyResult{}
	add := func(kind, ref string) {
		res.Mismatches = append(res.Mismatches, Mismatch{Kind: kind, Ref: ref})
	}
	// 1. 目录项指向的 inode 必须存活。
	seen := map[int]bool{}
	for _, en := range entries {
		if !liveInode[en.Inode] {
			add("目录项指向失效inode", en.Name)
		}
		seen[en.Inode] = true
	}
	// 2. 每个存活的文件 inode 必须有目录项且数据可校验。
	for _, f := range files {
		ref := fmt.Sprintf("inode:%d", f.Inode)
		if !liveInode[f.Inode] {
			add("文件inode未存活", ref)
			continue
		}
		if !seen[f.Inode] {
			add("存活文件缺少目录项", ref)
		}
		got, err := FileSum(dev, f.Blocks)
		if err != nil {
			add("数据块不可读", ref)
			continue
		}
		res.BlocksChecked += len(f.Blocks)
		if got != f.Sum {
			add("文件摘要不匹配", ref)
		}
		res.FilesChecked++
	}
	return res, nil
}
