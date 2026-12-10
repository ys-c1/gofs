package defrag

import (
	"context"
	"hash/crc32"
	"sync"
)

// SegmentState 是段在整理生命周期中的状态。
type SegmentState int

const (
	// SegActive 已发布、可正常读。
	SegActive SegmentState = iota
	// SegMoving 正在拷贝到目的区。
	SegMoving
	// SegSwitched 映射已切到目的区，源区间等待在读排空后回收。
	SegSwitched
)

// Segment 是一个搬迁单位（题面中的“段”）。
//
// Loc 是当前物理占用区间（布局单位，长度含段内死空间）；
// Live 是有效数据单位数（<= Loc.Len），搬迁字节按 Live*UnitBytes 计；
// Sum 是有效内容的 CRC32，拷贝后必须与之一致。
type Segment struct {
	ID    int64
	Loc   Extent
	Live  int64
	Sum   uint32
	State SegmentState
	// Gen 是内容代次：后台 churn 改写段内容时递增，一致性校验按代次取期望。
	Gen uint64
	// Packed 标记该段已被好策略搬进紧凑打包游程（密集、无内部死空间），
	// 后续轮次不再重复搬迁，除非 churn 又把它打散/改写。
	Packed bool
}

// LiveBytes 返回按 UnitBytes 换算的有效字节数。
func (s *Segment) LiveBytes(unitBytes int64) int64 { return s.Live * unitBytes }

// DataPlane 是字节级数据面：按绝对字节偏移读写。
//
// 生产实现可以是块设备/SSTable 存储；验收与测试用内存实现做真实的
// 拷贝与校验，规模场景用 ModelMover 走确定性记账而不分配 GB 级内存。
type DataPlane interface {
	ReadAt(off int64, p []byte) (int, error)
	WriteAt(off int64, p []byte) (int, error)
}

// MemDataPlane 是有界内存数据面，容量固定，读写不做校验（校验由 Mover/Engine 做）。
type MemDataPlane struct {
	mu   sync.RWMutex
	data []byte
}

// NewMemDataPlane 建一个 size 字节的内存数据面。
func NewMemDataPlane(size int64) *MemDataPlane {
	if size <= 0 {
		return &MemDataPlane{}
	}
	return &MemDataPlane{data: make([]byte, size)}
}

// Size 返回容量。
func (m *MemDataPlane) Size() int64 { return int64(len(m.data)) }

func (m *MemDataPlane) ReadAt(off int64, p []byte) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if off < 0 || off >= int64(len(m.data)) {
		return 0, ErrOutOfRange
	}
	n := copy(p, m.data[off:])
	return n, nil
}

func (m *MemDataPlane) WriteAt(off int64, p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(m.data)) {
		return 0, ErrOutOfRange
	}
	return copy(m.data[off:], p), nil
}

// Mover 执行单个段的有效数据搬迁。
//
// 实现必须：流式拷贝（缓冲不超过 quantum 对应的字节数）、逐量子调用
// yield（引擎在此做限速/自适应退让）、返回实际搬迁的布局单位数与
// 内容校验和；任何校验失败都返回错误，引擎会放弃本次切换。
type Mover interface {
	Relocate(ctx context.Context, seg *Segment, src, dst Extent, quantumUnits int64, yield func() error) (liveUnits int64, sum uint32, err error)
}

// ByteMover 通过 DataPlane 做真实的流式字节拷贝并做 CRC 校验。
//
// 它假定段的有效数据从 Loc.Start 起连续占 Live 个布局单位（真实并发
// 一致性测试按此构造）。拷贝使用一块可复用的有界缓冲，内存占用恒定。
type ByteMover struct {
	plane     DataPlane
	unitBytes int64
	buf       []byte
	mu        sync.Mutex // Relocate 串行使用复用缓冲；引擎本身也单飞
}

// NewByteMover 建字节搬运器；bufferBytes 为单块缓冲上限（<=1MiB 即可）。
func NewByteMover(plane DataPlane, unitBytes, bufferBytes int64) *ByteMover {
	if unitBytes <= 0 {
		unitBytes = 4096
	}
	if bufferBytes <= 0 {
		bufferBytes = 1 << 20
	}
	if bufferBytes > (1 << 20) {
		bufferBytes = 1 << 20
	}
	return &ByteMover{plane: plane, unitBytes: unitBytes, buf: make([]byte, bufferBytes)}
}

// Relocate 实现 Mover。
func (m *ByteMover) Relocate(ctx context.Context, seg *Segment, src, dst Extent, quantumUnits int64, yield func() error) (int64, uint32, error) {
	if seg.Live <= 0 {
		return 0, seg.Sum, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	liveBytes := seg.Live * m.unitBytes
	srcOff := src.Start * m.unitBytes
	dstOff := dst.Start * m.unitBytes
	if quantumUnits <= 0 {
		quantumUnits = seg.Live
	}
	chunkBytes := quantumUnits * m.unitBytes
	if chunkBytes > int64(len(m.buf)) {
		chunkBytes = int64(len(m.buf))
	}
	if chunkBytes <= 0 {
		chunkBytes = m.unitBytes
	}

	h := crc32.NewIEEE()
	var copied int64
	for copied < liveBytes {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		want := liveBytes - copied
		if want > chunkBytes {
			want = chunkBytes
		}
		p := m.buf[:want]
		n, err := m.plane.ReadAt(srcOff+copied, p)
		if err != nil {
			return 0, 0, err
		}
		if int64(n) != want {
			return 0, 0, ErrShortIO
		}
		h.Write(p[:n])
		if _, err := m.plane.WriteAt(dstOff+copied, p[:n]); err != nil {
			return 0, 0, err
		}
		copied += int64(n)
		// 每个量子边界退让一次，把设备时间让给前台读。
		if yield != nil && copied < liveBytes {
			if err := yield(); err != nil {
				return 0, 0, err
			}
		}
	}
	sum := h.Sum32()
	if sum != seg.Sum {
		return 0, 0, ErrChecksumMismatch
	}
	// 回读目的区再校验一次，防止“写了但没落稳”。
	rh := crc32.NewIEEE()
	var back int64
	for back < liveBytes {
		want := liveBytes - back
		if want > chunkBytes {
			want = chunkBytes
		}
		p := m.buf[:want]
		n, err := m.plane.ReadAt(dstOff+back, p)
		if err != nil {
			return 0, 0, err
		}
		rh.Write(p[:n])
		back += int64(n)
	}
	if rh.Sum32() != seg.Sum {
		return 0, 0, ErrChecksumMismatch
	}
	return seg.Live, sum, nil
}

// ModelMover 是规模场景的记账型搬运器：不分配 GB 级数据，只按段的
// 有效单位推进量子并返回构造时确定的校验和。引擎的状态机、单飞、
// 预算、限速回调与真实搬运器完全同一条代码路径。
type ModelMover struct {
	// QuantaPerMove 控制每个段拆成多少个量子回调；0 表示按 QuantumUnits 拆。
	QuantumUnits int64
}

// Relocate 实现 Mover。
func (m *ModelMover) Relocate(ctx context.Context, seg *Segment, _, _ Extent, quantumUnits int64, yield func() error) (int64, uint32, error) {
	if seg.Live <= 0 {
		return 0, seg.Sum, nil
	}
	if quantumUnits <= 0 {
		quantumUnits = m.QuantumUnits
	}
	if quantumUnits <= 0 {
		quantumUnits = 1
	}
	quanta := (seg.Live + quantumUnits - 1) / quantumUnits
	for q := int64(0); q < quanta; q++ {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if yield != nil && q+1 < quanta {
			if err := yield(); err != nil {
				return 0, 0, err
			}
		}
	}
	return seg.Live, seg.Sum, nil
}
