package kv

import (
	"encoding/binary"
	"hash/crc64"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
)

// DefaultSyncInterval 是组提交刷盘周期：把多条写入合并为一次 fsync，
// 在强杀语义下（SIGKILL 不丢页缓存）既保证已写帧不丢，又获得高吞吐。
const DefaultSyncInterval = 2 * time.Millisecond

// StoreStats 是 Store 的运行计数。
type StoreStats struct {
	Applies     int64
	Stale       int64
	Syncs       int64
	Keys        int
	WALBytes    int64
	Checkpoints int64
}

// Option 配置 Store。
type Option func(*Store)

// WithSyncInterval 设置后台组提交刷盘间隔；<=0 表示每次 Apply 后立即 Sync。
func WithSyncInterval(d time.Duration) Option {
	return func(s *Store) { s.syncInterval = d }
}

// Store 是单实例的版本化 KV：WAL + 内存表 + 快照检查点。
//
// 并发安全：mu 保护 cur 与 WAL 追加顺序；读路径用 RLock，直接服务内存，
// 点查延迟在微秒级。
type Store struct {
	dir          string
	wal          *WAL
	snapPath     string
	syncInterval time.Duration

	mu     sync.RWMutex
	cur    map[string]Version
	maxSeq uint64
	closed bool

	syncStop  chan struct{}
	syncDone  chan struct{}
	closeOnce sync.Once

	applies     atomic.Int64
	stale       atomic.Int64
	syncs       atomic.Int64
	checkpoints atomic.Int64
	walBytes    atomic.Int64
}

// Open 打开（或创建）dir 下的 Store：先加载快照，再重放 WAL。
func Open(dir string, opts ...Option) (*Store, error) {
	if dir == "" {
		return nil, model.ErrBadOption
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:          dir,
		snapPath:     filepath.Join(dir, "snap.bin"),
		cur:          make(map[string]Version),
		syncInterval: DefaultSyncInterval,
		syncStop:     make(chan struct{}),
		syncDone:     make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}

	// 1) 加载最近快照（若有）。
	if data, err := os.ReadFile(s.snapPath); err == nil {
		if err := s.loadSnapshot(data); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	// 2) 打开并【不截断】WAL，重放快照之后的记录。
	w, err := OpenWAL(filepath.Join(dir, "wal.log"))
	if err != nil {
		return nil, err
	}
	s.wal = w
	s.walBytes.Store(w.Size())

	n, torn, err := w.ReplayPayloads(func(payload []byte) error {
		rec, derr := DecodeRecord(payload)
		if derr != nil {
			return derr
		}
		s.applyReplay(rec)
		return nil
	})
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	if torn {
		// 丢弃强杀残留的半帧，保证后续追加从完整边界开始。
		if err := w.Reset(); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	_ = n

	// 3) 后台组提交刷盘。
	if s.syncInterval > 0 {
		go s.syncLoop()
	}
	return s, nil
}

func (s *Store) syncLoop() {
	t := time.NewTicker(s.syncInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			_ = s.wal.Sync()
			s.syncs.Add(1)
		case <-s.syncStop:
			close(s.syncDone)
			return
		}
	}
}

// applyReplay 为重放路径的版本化应用：只改内存，不重复写 WAL。
func (s *Store) applyReplay(rec Record) {
	if cur, ok := s.cur[rec.Key]; ok && cur.Seq >= rec.Seq {
		return
	}
	s.cur[rec.Key] = Version{
		Key:       rec.Key,
		Seq:       rec.Seq,
		OpID:      rec.OpID,
		Value:     append([]byte(nil), rec.Value...),
		Tombstone: rec.Tombstone,
	}
	if rec.Seq > s.maxSeq {
		s.maxSeq = rec.Seq
	}
}

// Apply 版本化写入。序号不高于当前版本的记录被丢弃（Stale），
// 因此同一记录的重复/乱序投递幂等。
func (s *Store) Apply(rec Record) (ApplyOutcome, error) {
	if rec.Key == "" || rec.Seq == 0 {
		return 0, model.ErrBadOption
	}
	payload := EncodeRecord(rec)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	if cur, ok := s.cur[rec.Key]; ok && cur.Seq >= rec.Seq {
		s.stale.Add(1)
		return Stale, nil
	}
	if err := s.wal.Append(payload); err != nil {
		return 0, err
	}
	s.walBytes.Add(int64(8 + len(payload)))
	s.cur[rec.Key] = Version{
		Key:       rec.Key,
		Seq:       rec.Seq,
		OpID:      rec.OpID,
		Value:     append([]byte(nil), rec.Value...),
		Tombstone: rec.Tombstone,
	}
	if rec.Seq > s.maxSeq {
		s.maxSeq = rec.Seq
	}
	s.applies.Add(1)
	if s.syncInterval <= 0 {
		if err := s.wal.Sync(); err != nil {
			return Applied, err
		}
		s.syncs.Add(1)
	}
	return Applied, nil
}

// Get 返回键的当前版本（Value 为副本，调用方可安全持有）。
func (s *Store) Get(key string) (Version, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.cur[key]
	if !ok {
		return Version{}, false
	}
	v.Key = key // 以查询键为权威，防止任何构造路径遗漏 Key 字段
	v.Value = append([]byte(nil), v.Value...)
	return v, true
}

// Scan 返回 [lo, hi) 区间内所有键的当前版本，按 key 字典序；
// lo/hi 为空表示不设界。
func (s *Store) Scan(lo, hi string) []Version {
	s.mu.RLock()
	keys := make([]string, 0, len(s.cur))
	for k := range s.cur {
		if (lo == "" || k >= lo) && (hi == "" || k < hi) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]Version, 0, len(keys))
	for _, k := range keys {
		v := s.cur[k]
		v.Key = k // 以 map 键为权威，保证返回版本携带正确 Key
		v.Value = append([]byte(nil), v.Value...)
		out = append(out, v)
	}
	s.mu.RUnlock()
	return out
}

// Digest 是区间状态的紧凑指纹：键数、最高序号、crc64(有序的 键|序号|OpID|值)。
// 两个副本 Digest 相同即认为该区间状态一致（对账时若不同再全量扫描修复）。
// 注意：必须按键排序后再哈希，否则 map 随机遍历序会让相同状态产生不同指纹。
func (s *Store) Digest(lo, hi string) (count int, checksum uint64, maxSeq uint64) {
	s.mu.RLock()
	keys := make([]string, 0, len(s.cur))
	for k := range s.cur {
		if (lo == "" || k >= lo) && (hi == "" || k < hi) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	tab := crc64.MakeTable(crc64.ISO)
	h := crc64.New(tab)
	var u8 [8]byte
	for _, k := range keys {
		v := s.cur[k]
		count++
		if v.Seq > maxSeq {
			maxSeq = v.Seq
		}
		binary.Write(h, binary.LittleEndian, []byte(k))
		h.Write([]byte{0})
		binary.LittleEndian.PutUint64(u8[:], v.Seq)
		h.Write(u8[:])
		h.Write([]byte{0})
		binary.Write(h, binary.LittleEndian, []byte(v.OpID))
		h.Write([]byte{0})
		h.Write(v.Value)
		tomb := byte(0)
		if v.Tombstone {
			tomb = 1
		}
		h.Write([]byte{0, tomb})
	}
	s.mu.RUnlock()
	return count, h.Sum64(), maxSeq
}

// Sync 强制刷盘。
func (s *Store) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if err := s.wal.Sync(); err != nil {
		return err
	}
	s.syncs.Add(1)
	return nil
}

// Checkpoint 生成全量快照并轮转清空 WAL，返回轮转前 WAL 字节数。
// 检查点期间持写锁，Apply 暂时阻塞；对本规模场景耗时亚毫秒~毫秒级。
func (s *Store) Checkpoint() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	if err := s.wal.Sync(); err != nil {
		return 0, err
	}
	before := s.wal.Size()

	snap := encodeSnapshot(s.cur)
	tmp := s.snapPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return before, err
	}
	if _, err := f.Write(snap); err != nil {
		_ = f.Close()
		return before, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return before, err
	}
	if err := f.Close(); err != nil {
		return before, err
	}
	if err := os.Rename(tmp, s.snapPath); err != nil {
		return before, err
	}
	if err := s.wal.Reset(); err != nil {
		return before, err
	}
	s.walBytes.Store(0)
	s.checkpoints.Add(1)
	return before, nil
}

// Stats 返回计数快照。
func (s *Store) Stats() StoreStats {
	s.mu.RLock()
	keys := len(s.cur)
	s.mu.RUnlock()
	return StoreStats{
		Applies:     s.applies.Load(),
		Stale:       s.stale.Load(),
		Syncs:       s.syncs.Load(),
		Keys:        keys,
		WALBytes:    s.walBytes.Load(),
		Checkpoints: s.checkpoints.Load(),
	}
}

// MaxSeq 返回当前已应用的最高序号。
func (s *Store) MaxSeq() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maxSeq
}

// Close 停止后台刷盘、最终 fsync 并关闭 WAL。
func (s *Store) Close() error {
	var err error
	s.closeOnce.Do(func() {
		if s.syncInterval > 0 {
			close(s.syncStop)
			<-s.syncDone
		}
		s.mu.Lock()
		s.closed = true
		if werr := s.wal.Sync(); werr != nil && err == nil {
			err = werr
		}
		if cerr := s.wal.Close(); cerr != nil && err == nil {
			err = cerr
		}
		s.mu.Unlock()
	})
	return err
}

// encodeSnapshot 编码全量内存表：
// [4B magic "KVS1"][4B 记录数] 后接若干 [4B 帧长][EncodeRecord(Record)]。
func encodeSnapshot(cur map[string]Version) []byte {
	keys := make([]string, 0, len(cur))
	for k := range cur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	buf := make([]byte, 0, 64)
	buf = append(buf, 'K', 'V', 'S', '1')
	var u4 [4]byte
	binary.LittleEndian.PutUint32(u4[:], uint32(len(keys)))
	buf = append(buf, u4[:]...)
	for _, k := range keys {
		v := cur[k]
		rec := Record{Seq: v.Seq, OpID: v.OpID, Key: k, Value: v.Value, Tombstone: v.Tombstone}
		payload := EncodeRecord(rec)
		binary.LittleEndian.PutUint32(u4[:], uint32(len(payload)))
		buf = append(buf, u4[:]...)
		buf = append(buf, payload...)
	}
	return buf
}

func (s *Store) loadSnapshot(data []byte) error {
	if len(data) < 8 || string(data[:4]) != "KVS1" {
		return model.ErrCorrupt
	}
	n := int(binary.LittleEndian.Uint32(data[4:8]))
	off := 8
	for i := 0; i < n; i++ {
		if off+4 > len(data) {
			return model.ErrCorrupt
		}
		ln := int(binary.LittleEndian.Uint32(data[off : off+4]))
		off += 4
		if ln <= 0 || off+ln > len(data) {
			return model.ErrCorrupt
		}
		rec, err := DecodeRecord(data[off : off+ln])
		if err != nil {
			return err
		}
		off += ln
		s.applyReplay(rec)
	}
	return nil
}
