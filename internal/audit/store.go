package audit

import (
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gofs/internal/model"
)

// 段文件命名：
//
//	seg-000001.log      活跃段（正在追加的 raw 帧）
//	seg-000001.raw      已轮转封存、等待/正在 gzip 的 raw 段
//	seg-000001.gz       已压缩封存段
//	seg-000001.gz.tmp   压缩中的临时文件（崩溃残留，打开时清理）
//
// 帧格式（小端）：
//
//	magic "AULG" (4) | bodyLen uint32 (4) | body | crc32-IEEE(body) (4)
//	body = version(1)=1 | flags(1)=0 | seq int64 | inode int64 |
//	       kindLen uint16 | kind bytes
const (
	frameMagic0         = 'A'
	frameMagic1         = 'U'
	frameMagic2         = 'L'
	frameMagic3         = 'G'
	frameVersion   byte = 1
	frameHeaderLen      = 8
	frameCRCLen         = 4
	frameMinBody        = 20 // version+flags+seq+inode+kindLen
	frameMaxBody        = 1 << 20

	segStateActive = "active"
	segStateRaw    = "raw"
	segStateGZ     = "gz"

	segDirName   = "segments"
	metaFileName = "audit.meta.json"
)

var (
	errCleanEOF = errors.New("audit: 帧边界干净结束")
	errBadMagic = errors.New("audit: 帧魔数错误")
	errBadLen   = errors.New("audit: 帧长度非法")
	errCRC      = errors.New("audit: 帧校验失败")
	errVersion  = errors.New("audit: 帧版本不支持")
	errBadBody  = errors.New("audit: 帧体长度不一致")
)

// Options 控制文件日志的段轮转、压缩与容量策略。
type Options struct {
	// SegmentBytes 活跃段写入字节阈值，达到后立即轮转（默认 64MiB）。
	SegmentBytes int64
	// MaxBytes 日志目录物理占用上限，超过后从最老的封存段开始回收
	// （默认 2GiB，即题面要求的日志占用上限）。
	MaxBytes int64
	// Compress 封存段是否后台 gzip 压缩（默认 true）。
	Compress bool
	// Durable 每条记录是否 fsync（默认 false：单次 write 进页缓存，
	// 写入耗时稳定在微秒级；需要掉电持久化时开启或调用 Sync）。
	Durable bool
}

// Option 修改 Options。
type Option func(*Options)

// WithSegmentBytes 设置段轮转阈值。
func WithSegmentBytes(n int64) Option {
	return func(o *Options) { o.SegmentBytes = n }
}

// WithMaxBytes 设置日志目录占用上限。
func WithMaxBytes(n int64) Option {
	return func(o *Options) { o.MaxBytes = n }
}

// WithCompression 设置封存段是否 gzip 压缩。
func WithCompression(on bool) Option {
	return func(o *Options) { o.Compress = on }
}

// WithDurable 设置每条记录后是否 fsync。
func WithDurable(on bool) Option {
	return func(o *Options) { o.Durable = on }
}

func defaultOptions() Options {
	return Options{
		SegmentBytes: 64 << 20,
		MaxBytes:     2 << 30, // 2GiB
		Compress:     true,
	}
}

// metaFile 是序号水位 sidecar：段被容量回收后，重开也不会复用旧序号。
type metaFile struct {
	Version   int    `json:"version"`
	NextSeq   int    `json:"nextSeq"`
	UpdatedAt string `json:"updatedAt"`
}

// segRef 是磁盘上一个段文件的定位信息。
type segRef struct {
	id   int
	kind byte // 'L'=.log 活跃 raw，'R'=.raw 封存 raw，'G'=.gz，'T'=.gz.tmp
	path string
}

// store 是分段文件后端。追加路径字段只在 Log.mu 临界区内访问；
// 后台压缩/容量协程只触碰各自的封存文件与 s.infos/s.capCh。
type store struct {
	dir    string
	segDir string
	opt    Options

	// 追加路径状态（Log.mu 保护）。
	activeFile      *os.File
	activeID        int
	activePath      string
	activeBytes     int64
	activeCount     int
	activeFirstSeq  int
	lastSeq         int
	totalFrameBytes int64

	mu    sync.Mutex
	infos map[int]*SegmentInfo

	cw    sync.WaitGroup // 压缩协程
	capWg sync.WaitGroup // 容量收敛协程

	capCh   chan struct{}
	stopCap chan struct{}
	capMu   sync.Mutex

	closed bool
}

// Open 打开或创建 dir 下的文件审计日志：扫描全部段、校验 CRC、
// 截断撕裂尾帧、重建内存索引与序号水位，并启动后台压缩/容量收敛。
func Open(dir string, opts ...Option) (*Log, error) {
	if dir == "" {
		return nil, errors.New("audit: Open 目录不能为空")
	}
	o := defaultOptions()
	for _, fn := range opts {
		fn(&o)
	}
	if o.SegmentBytes <= 0 {
		o.SegmentBytes = 64 << 20
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 2 << 30
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	segDir := filepath.Join(dir, segDirName)
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		return nil, err
	}

	s := &store{
		dir:     dir,
		segDir:  segDir,
		opt:     o,
		infos:   make(map[int]*SegmentInfo),
		capCh:   make(chan struct{}, 1),
		stopCap: make(chan struct{}),
	}

	// 清理上次压缩崩溃留下的临时文件。
	if entries, err := os.ReadDir(segDir); err == nil {
		for _, e := range entries {
			if _, kind, ok := parseSegName(e.Name()); ok && kind == 'T' {
				_ = os.Remove(filepath.Join(segDir, e.Name()))
			}
		}
	}

	metaNext := readMetaNextSeq(dir)
	recovered, activeID, activeSize, activeOps, rawLeft, err := s.recover()
	if err != nil {
		return nil, err
	}
	if activeID == 0 {
		activeID = 1
	}
	activePath := segPath(segDir, activeID, 'L')
	f, err := os.OpenFile(activePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s.activeFile = f
	s.activeID = activeID
	s.activePath = activePath
	s.activeBytes = activeSize
	if len(activeOps) > 0 {
		s.activeCount = len(activeOps)
		s.activeFirstSeq = activeOps[0].Seq
		s.lastSeq = activeOps[len(activeOps)-1].Seq
	}

	s.capWg.Add(1)
	go s.capLoop()
	if o.Compress {
		for _, r := range rawLeft {
			s.cw.Add(1)
			go s.compressSegment(r.id, r.path)
		}
	}

	l := &Log{st: s, seqAlloc: 1}
	for _, op := range recovered {
		l.indexLocked(op)
		l.ops = append(l.ops, op)
	}
	if metaNext > l.seqAlloc {
		l.seqAlloc = metaNext
	}
	if maxSeq := maxOpSeq(recovered); maxSeq+1 > l.seqAlloc {
		l.seqAlloc = maxSeq + 1
	}
	return l, nil
}

func segPath(segDir string, id int, kind byte) string {
	switch kind {
	case 'L':
		return filepath.Join(segDir, fmt.Sprintf("seg-%06d.log", id))
	case 'R':
		return filepath.Join(segDir, fmt.Sprintf("seg-%06d.raw", id))
	case 'G':
		return filepath.Join(segDir, fmt.Sprintf("seg-%06d.gz", id))
	default:
		return filepath.Join(segDir, fmt.Sprintf("seg-%06d", id))
	}
}

// parseSegName 解析段文件名，返回编号与类型。
func parseSegName(name string) (id int, kind byte, ok bool) {
	const prefix = "seg-"
	if !strings.HasPrefix(name, prefix) {
		return 0, 0, false
	}
	rest := name[len(prefix):]
	switch {
	case strings.HasSuffix(rest, ".gz.tmp"):
		n, err := strconv.Atoi(strings.TrimSuffix(rest, ".gz.tmp"))
		return n, 'T', err == nil
	case strings.HasSuffix(rest, ".log"):
		n, err := strconv.Atoi(strings.TrimSuffix(rest, ".log"))
		return n, 'L', err == nil
	case strings.HasSuffix(rest, ".raw"):
		n, err := strconv.Atoi(strings.TrimSuffix(rest, ".raw"))
		return n, 'R', err == nil
	case strings.HasSuffix(rest, ".gz"):
		n, err := strconv.Atoi(strings.TrimSuffix(rest, ".gz"))
		return n, 'G', err == nil
	default:
		return 0, 0, false
	}
}

func listSegRefs(segDir string) []segRef {
	entries, err := os.ReadDir(segDir)
	if err != nil {
		return nil
	}
	var refs []segRef
	for _, e := range entries {
		id, kind, ok := parseSegName(e.Name())
		if !ok {
			continue
		}
		refs = append(refs, segRef{id: id, kind: kind, path: filepath.Join(segDir, e.Name())})
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].id != refs[j].id {
			return refs[i].id < refs[j].id
		}
		// 同编号理论上只有一种形态；让活跃 .log 排在最后。
		order := map[byte]int{'G': 0, 'R': 1, 'T': 2, 'L': 3}
		return order[refs[i].kind] < order[refs[j].kind]
	})
	return refs
}

// recover 按编号顺序重放所有段。活跃 .log 的撕裂尾帧会被截断；
// 返回全部有效记录、活跃段编号/有效字节/活跃段记录，以及崩溃残留 .raw。
func (s *store) recover() (recovered []Op, activeID int, activeSize int64, activeOps []Op, rawLeft []segRef, err error) {
	for _, r := range listSegRefs(s.segDir) {
		switch r.kind {
		case 'G':
			ops, rerr := scanGzSegment(r.path)
			if rerr != nil {
				return nil, 0, 0, nil, nil, rerr
			}
			recovered = append(recovered, ops...)
			s.putInfo(infoFromOps(r.id, segStateGZ, fileSize(r.path), ops))
		case 'R':
			ops, _, rerr := scanRawSegment(r.path, false)
			if rerr != nil {
				return nil, 0, 0, nil, nil, rerr
			}
			recovered = append(recovered, ops...)
			s.putInfo(infoFromOps(r.id, segStateRaw, fileSize(r.path), ops))
			rawLeft = append(rawLeft, r)
		case 'L':
			ops, validEnd, rerr := scanRawSegment(r.path, true)
			if rerr != nil {
				return nil, 0, 0, nil, nil, rerr
			}
			recovered = append(recovered, ops...)
			activeID = r.id
			activeSize = validEnd
			activeOps = ops
		case 'T':
			// 已在 Open 开头清理。
		}
	}
	return recovered, activeID, activeSize, activeOps, rawLeft, nil
}

func (s *store) putInfo(info *SegmentInfo) {
	s.mu.Lock()
	s.infos[info.ID] = info
	s.mu.Unlock()
}

func infoFromOps(id int, state string, size int64, ops []Op) *SegmentInfo {
	info := &SegmentInfo{ID: id, State: state, Bytes: size, Records: len(ops)}
	if len(ops) > 0 {
		info.SeqStart = ops[0].Seq
		info.SeqEnd = ops[len(ops)-1].Seq
	}
	return info
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

func maxOpSeq(ops []Op) int {
	max := 0
	for _, o := range ops {
		if o.Seq > max {
			max = o.Seq
		}
	}
	return max
}

// encodeFrame 把一条记录编码为完整帧。
func encodeFrame(o Op) ([]byte, error) {
	if len(o.Kind) > 65535 {
		return nil, model.ErrBadOption
	}
	bodyLen := frameMinBody + len(o.Kind)
	frame := make([]byte, 0, frameHeaderLen+bodyLen+frameCRCLen)
	frame = append(frame, frameMagic0, frameMagic1, frameMagic2, frameMagic3)
	var lb [4]byte
	binary.LittleEndian.PutUint32(lb[:], uint32(bodyLen))
	frame = append(frame, lb[:]...)

	body := make([]byte, 0, bodyLen)
	body = append(body, frameVersion, 0)
	var nb [8]byte
	binary.LittleEndian.PutUint64(nb[:], uint64(int64(o.Seq)))
	body = append(body, nb[:]...)
	binary.LittleEndian.PutUint64(nb[:], uint64(int64(o.Inode)))
	body = append(body, nb[:]...)
	var kb [2]byte
	binary.LittleEndian.PutUint16(kb[:], uint16(len(o.Kind)))
	body = append(body, kb[:]...)
	body = append(body, o.Kind...)

	var cb [4]byte
	binary.LittleEndian.PutUint32(cb[:], crc32.ChecksumIEEE(body))
	frame = append(frame, body...)
	frame = append(frame, cb[:]...)
	return frame, nil
}

// decodeFrame 从 r 读取一帧。成功返回记录与帧总长度；
// 干净 EOF（帧间无字节）返回 errCleanEOF。
func decodeFrame(r io.Reader) (Op, int, error) {
	var hdr [frameHeaderLen]byte
	n, err := io.ReadFull(r, hdr[:])
	if err == io.EOF && n == 0 {
		return Op{}, 0, errCleanEOF
	}
	if err != nil {
		return Op{}, n, errBadMagic // 撕裂的帧头
	}
	if hdr[0] != frameMagic0 || hdr[1] != frameMagic1 ||
		hdr[2] != frameMagic2 || hdr[3] != frameMagic3 {
		return Op{}, frameHeaderLen, errBadMagic
	}
	bodyLen := int(binary.LittleEndian.Uint32(hdr[4:]))
	if bodyLen < frameMinBody || bodyLen > frameMaxBody {
		return Op{}, frameHeaderLen, errBadLen
	}
	body := make([]byte, bodyLen)
	if _, err := io.ReadFull(r, body); err != nil {
		return Op{}, frameHeaderLen + bodyLen, errBadLen // 撕裂帧体
	}
	var crcBuf [frameCRCLen]byte
	if _, err := io.ReadFull(r, crcBuf[:]); err != nil {
		return Op{}, frameHeaderLen + bodyLen + frameCRCLen, errCRC // 撕裂 CRC
	}
	if binary.LittleEndian.Uint32(crcBuf[:]) != crc32.ChecksumIEEE(body) {
		return Op{}, frameHeaderLen + bodyLen + frameCRCLen, errCRC
	}
	if body[0] != frameVersion {
		return Op{}, frameHeaderLen + bodyLen + frameCRCLen, errVersion
	}
	seq := int(int64(binary.LittleEndian.Uint64(body[2:10])))
	inode := int(int64(binary.LittleEndian.Uint64(body[10:18])))
	kindLen := int(binary.LittleEndian.Uint16(body[18:20]))
	if frameMinBody+kindLen != bodyLen {
		return Op{}, frameHeaderLen + bodyLen + frameCRCLen, errBadBody
	}
	kind := string(body[frameMinBody : frameMinBody+kindLen])
	return Op{Inode: inode, Kind: kind, Seq: seq},
		frameHeaderLen + bodyLen + frameCRCLen, nil
}

// scanRawSegment 顺序扫描 raw 段。truncateTail=true 时（活跃段）
// 把首个坏帧之后的撕裂尾巴截掉，返回最后一个有效帧结束偏移。
func scanRawSegment(path string, truncateTail bool) ([]Op, int64, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	var ops []Op
	var pos, validEnd int64
	for {
		op, frameLen, derr := decodeFrame(f)
		if derr == nil {
			ops = append(ops, op)
			pos += int64(frameLen)
			validEnd = pos
			continue
		}
		if errors.Is(derr, errCleanEOF) {
			break
		}
		if truncateTail {
			_ = f.Truncate(validEnd)
		}
		break
	}
	return ops, validEnd, nil
}

// scanGzSegment 扫描 gzip 段；段内出现坏帧时保留此前的有效记录。
func scanGzSegment(path string) ([]Op, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	var ops []Op
	for {
		op, _, derr := decodeFrame(gz)
		if derr == nil {
			ops = append(ops, op)
			continue
		}
		break // 干净结束或段内损坏：都停止本段扫描
	}
	return ops, nil
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// append 写入一条帧；调用方必须持有 Log.mu（序列化所有追加）。
func (s *store) append(o Op) error {
	frame, err := encodeFrame(o)
	if err != nil {
		return err
	}
	if s.opt.Durable {
		if err := writeAll(s.activeFile, frame); err != nil {
			return err
		}
		if err := s.activeFile.Sync(); err != nil {
			return err
		}
	} else {
		if err := writeAll(s.activeFile, frame); err != nil {
			return err
		}
	}
	s.activeBytes += int64(len(frame))
	s.totalFrameBytes += int64(len(frame))
	s.activeCount++
	if s.activeFirstSeq == 0 {
		s.activeFirstSeq = o.Seq
	}
	s.lastSeq = o.Seq
	if s.activeBytes >= s.opt.SegmentBytes {
		return s.rotateLocked()
	}
	return nil
}

// rotateLocked 轮转活跃段：关闭并改名封存、写序号水位、开新活跃段，
// 然后把压缩/容量收敛交给后台协程。重活不在写入关键路径上。
func (s *store) rotateLocked() error {
	oldID := s.activeID
	if err := s.activeFile.Close(); err != nil {
		return err
	}
	rawPath := segPath(s.segDir, oldID, 'R')
	if err := os.Rename(s.activePath, rawPath); err != nil {
		return err
	}
	// 水位 best-effort：恢复时还会用段内最大序号兜底。
	_ = s.writeMeta(s.lastSeq + 1)

	info := &SegmentInfo{
		ID:       oldID,
		State:    segStateRaw,
		Bytes:    s.activeBytes,
		Records:  s.activeCount,
		SeqStart: s.activeFirstSeq,
		SeqEnd:   s.lastSeq,
	}
	s.mu.Lock()
	s.infos[oldID] = info
	s.mu.Unlock()

	newID := oldID + 1
	newPath := segPath(s.segDir, newID, 'L')
	f, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	s.activeFile = f
	s.activeID = newID
	s.activePath = newPath
	s.activeBytes = 0
	s.activeCount = 0
	s.activeFirstSeq = 0

	if s.opt.Compress {
		s.cw.Add(1)
		go s.compressSegment(oldID, rawPath)
	}
	s.triggerCap()
	return nil
}

// compressSegment 把封存 raw 段压成 gz（BestSpeed：审计记录重复性高，
// 压缩比大且 CPU 开销小），完成后原子改名并更新段信息。
func (s *store) compressSegment(id int, rawPath string) {
	defer s.cw.Done()
	gzPath := strings.TrimSuffix(rawPath, ".raw") + ".gz"
	tmpPath := gzPath + ".tmp"
	_ = os.Remove(tmpPath)

	in, err := os.Open(rawPath)
	if err != nil {
		return
	}
	out, err := os.Create(tmpPath)
	if err != nil {
		_ = in.Close()
		return
	}
	gw, err := gzip.NewWriterLevel(out, gzip.BestSpeed)
	if err != nil {
		_ = out.Close()
		_ = in.Close()
		_ = os.Remove(tmpPath)
		return
	}
	copyBuf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(gw, in, copyBuf); err != nil {
		_ = gw.Close()
		_ = out.Close()
		_ = in.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := gw.Close(); err != nil {
		_ = out.Close()
		_ = in.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := out.Close(); err != nil {
		_ = in.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := in.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, gzPath); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Remove(rawPath)

	size := fileSize(gzPath)
	s.mu.Lock()
	if info, ok := s.infos[id]; ok {
		info.State = segStateGZ
		info.Bytes = size
	} else {
		s.infos[id] = infoFromOps(id, segStateGZ, size, nil)
	}
	s.mu.Unlock()
	s.triggerCap()
}

// capLoop 串行响应容量收敛触发。
func (s *store) capLoop() {
	defer s.capWg.Done()
	for {
		select {
		case <-s.capCh:
			s.enforceCap()
		case <-s.stopCap:
			return
		}
	}
}

func (s *store) triggerCap() {
	select {
	case s.capCh <- struct{}{}:
	default:
	}
}

// enforceCap 在目录占用超过 MaxBytes 时，从最老的已完成封存段开始删除，
// 直到回到上限以内。活跃 .log 段永不回收。
func (s *store) enforceCap() {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	if s.opt.MaxBytes <= 0 {
		return
	}
	for {
		if s.dirUsage() <= s.opt.MaxBytes {
			return
		}
		candidate := s.oldestReclaimable()
		if candidate == "" {
			return
		}
		if err := os.Remove(candidate); err != nil {
			return
		}
		if id, _, ok := parseSegName(filepath.Base(candidate)); ok {
			s.mu.Lock()
			delete(s.infos, id)
			s.mu.Unlock()
		}
	}
}

// oldestReclaimable 返回最老的可回收段：压缩模式下只回收 .gz
// （.raw 可能正被压缩协程读取）；关闭压缩时可回收 .raw。
func (s *store) oldestReclaimable() string {
	entries, err := os.ReadDir(s.segDir)
	if err != nil {
		return ""
	}
	bestID := -1
	bestPath := ""
	for _, e := range entries {
		id, kind, ok := parseSegName(e.Name())
		if !ok {
			continue
		}
		if kind != 'G' && !(kind == 'R' && !s.opt.Compress) {
			continue
		}
		if bestID == -1 || id < bestID {
			bestID = id
			bestPath = filepath.Join(s.segDir, e.Name())
		}
	}
	return bestPath
}

func (s *store) dirUsage() int64 {
	var total int64
	_ = filepath.WalkDir(s.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, ferr := d.Info(); ferr == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (s *store) syncActive() error {
	if s.activeFile == nil {
		return nil
	}
	return s.activeFile.Sync()
}

func (s *store) waitBackground() {
	s.cw.Wait()
}

func (s *store) snapshotSegments() []SegmentInfo {
	s.mu.Lock()
	infos := make([]SegmentInfo, 0, len(s.infos)+1)
	for _, info := range s.infos {
		cp := *info
		infos = append(infos, cp)
	}
	s.mu.Unlock()
	// 调用方持有 Log.mu，追加路径字段不会并发变化。
	if s.activeFile != nil {
		infos = append(infos, SegmentInfo{
			ID:       s.activeID,
			State:    segStateActive,
			Bytes:    s.activeBytes,
			Records:  s.activeCount,
			SeqStart: s.activeFirstSeq,
			SeqEnd:   s.lastSeq,
		})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return infos
}

// close 干净关闭活跃段、写最终水位、做最后一次容量收敛并等待后台任务。
// 调用方持有 Log.mu。
func (s *store) close(finalNextSeq int) error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.activeFile != nil {
		_ = s.activeFile.Sync()
		if err := s.activeFile.Close(); err != nil {
			return err
		}
		s.activeFile = nil
	}
	_ = s.writeMeta(finalNextSeq)
	// 先等所有压缩段落盘（它们只会让占用下降或触发新的回收），
	// 再做最终容量收敛，保证 Close 返回后 DiskUsage 已稳定在上限内。
	s.cw.Wait()
	s.enforceCap()
	close(s.stopCap)
	s.capWg.Wait()
	return nil
}

func readMetaNextSeq(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, metaFileName))
	if err != nil {
		return 0
	}
	var m metaFile
	if err := json.Unmarshal(data, &m); err != nil {
		return 0
	}
	return m.NextSeq
}

func (s *store) writeMeta(nextSeq int) error {
	m := metaFile{
		Version:   1,
		NextSeq:   nextSeq,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, metaFileName+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, metaFileName))
}
