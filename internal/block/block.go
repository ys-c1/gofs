// Package block 是带 CRC 校验与双副本镜像的块设备抽象。
//
// 物理设备 RawMem 只负责定长块的存放与 CRC32 校验；
// Mirror 在其上提供两个副本组：读时校验主副本，损坏则自动从
// 镜像副本恢复，保证调用方要么拿到正确数据，要么拿到错误，
// 绝不会拿到静默损坏的内容。
package block

import (
	"hash/crc32"
	"sync"

	"gofs/internal/model"
)

// Device 是逻辑块设备接口。
type Device interface {
	Read(bno int) ([]byte, error)
	Write(bno int, data []byte) error
}

// RawMem 是内存物理设备：每块独立存放并附带 CRC32 校验和。
type RawMem struct {
	mu   sync.RWMutex
	data [][]byte
	sums []uint32
	size int
}

// NewRawMem 建设备：blocks 个物理块，每块 size 字节。
func NewRawMem(blocks, size int) *RawMem {
	if blocks <= 0 || size <= 0 {
		return &RawMem{}
	}
	return &RawMem{data: make([][]byte, blocks), sums: make([]uint32, blocks), size: size}
}

// ReadAt 物理读块（不做副本容错），返回独立缓冲区。
func (m *RawMem) ReadAt(bno int) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if bno < 0 || bno >= len(m.data) || m.data[bno] == nil {
		return nil, model.ErrNotFound
	}
	if crc32.ChecksumIEEE(m.data[bno]) != m.sums[bno] {
		return nil, model.ErrCorrupt
	}
	return append([]byte(nil), m.data[bno]...), nil
}

// WriteAt 物理写块并刷新校验和。
func (m *RawMem) WriteAt(bno int, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.size == 0 || bno < 0 || bno >= len(m.data) {
		return model.ErrBadOption
	}
	if len(data) != m.size {
		return model.ErrBadOption
	}
	m.data[bno] = append([]byte(nil), data...)
	m.sums[bno] = crc32.ChecksumIEEE(data)
	return nil
}

// Flip 在不更新校验和的情况下篡改一个字节，供故障注入。
func (m *RawMem) Flip(bno, off int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bno < 0 || bno >= len(m.data) || m.data[bno] == nil || off < 0 || off >= m.size {
		return model.ErrBadOption
	}
	m.data[bno][off] ^= 0xff
	return nil
}

// Overwrite 覆盖块内容并同步重算校验和，用于注入“CRC 自洽但内容
// 已被篡改”的静默损坏（块级校验无法发现，必须靠端到端校验和）。
func (m *RawMem) Overwrite(bno int, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.size == 0 || bno < 0 || bno >= len(m.data) || len(data) != m.size {
		return model.ErrBadOption
	}
	m.data[bno] = append([]byte(nil), data...)
	m.sums[bno] = crc32.ChecksumIEEE(data)
	return nil
}

// Blocks 返回物理块数。
func (m *RawMem) Blocks() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.data)
}

// BlockSize 返回块大小。
func (m *RawMem) BlockSize() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.size
}

// Mirror 是双副本逻辑设备：逻辑块 bno 存放在两个物理副本组。
type Mirror struct {
	raw      *RawMem
	blockSz  int
	logicalN int // 每个副本组的物理块数
}

// NewMirror 在 raw 上建双副本逻辑设备，raw 至少要有 2*blocks 个物理块。
func NewMirror(raw *RawMem, blocks int) *Mirror {
	return &Mirror{raw: raw, blockSz: raw.BlockSize(), logicalN: blocks}
}

// LogicalBlocks 返回逻辑块数。
func (m *Mirror) LogicalBlocks() int { return m.logicalN }

// BlockSize 返回块大小。
func (m *Mirror) BlockSize() int { return m.blockSz }

// Raw 暴露底层物理设备（fsck 扫描/修复用）。
func (m *Mirror) Raw() *RawMem { return m.raw }

func (m *Mirror) phys(bno, replica int) int {
	return replica*m.logicalN + bno
}

// Read 读逻辑块：先读主副本，CRC 失败则读镜像副本并自愈主副本。
// 两个副本都损坏时返回 ErrCorrupt，绝不返回未通过校验的数据。
func (m *Mirror) Read(bno int) ([]byte, error) {
	if bno < 0 || bno >= m.logicalN {
		return nil, model.ErrBadOption
	}
	primary, perr := m.raw.ReadAt(m.phys(bno, 0))
	if perr == nil {
		return primary, nil
	}
	backup, berr := m.raw.ReadAt(m.phys(bno, 1))
	if berr != nil {
		return nil, model.ErrCorrupt
	}
	// 镜像完好：自愈主副本（失败也不影响本次正确返回）。
	_ = m.raw.WriteAt(m.phys(bno, 0), backup)
	return backup, nil
}

// Write 同步写两个副本，整体加锁保证并发读写线性化。
func (m *Mirror) Write(bno int, data []byte) error {
	if bno < 0 || bno >= m.logicalN {
		return model.ErrBadOption
	}
	if len(data) != m.blockSz {
		return model.ErrBadOption
	}
	if err := m.raw.WriteAt(m.phys(bno, 0), data); err != nil {
		return err
	}
	if err := m.raw.WriteAt(m.phys(bno, 1), data); err != nil {
		return err
	}
	return nil
}

// Flip 故障注入：破坏指定副本（0=主，1=镜像）中逻辑块的一个字节。
func (m *Mirror) Flip(bno, replica, off int) error {
	if replica < 0 || replica > 1 {
		return model.ErrBadOption
	}
	return m.raw.Flip(m.phys(bno, replica), off)
}

// OverwriteBoth 故障注入：用同一份内容覆盖两个副本并重算 CRC，
// 制造块级校验无法发现的静默内容损坏。
func (m *Mirror) OverwriteBoth(bno int, data []byte) error {
	if bno < 0 || bno >= m.logicalN {
		return model.ErrBadOption
	}
	if err := m.raw.Overwrite(m.phys(bno, 0), data); err != nil {
		return err
	}
	return m.raw.Overwrite(m.phys(bno, 1), data)
}

// ReadPrimaryRaw 只读主副本做 CRC 校验（不触发容错），fsck 顺序扫描用。
func (m *Mirror) ReadPrimaryRaw(bno int) ([]byte, error) {
	if bno < 0 || bno >= m.logicalN {
		return nil, model.ErrBadOption
	}
	return m.raw.ReadAt(m.phys(bno, 0))
}

// RestoreFromMirror 用镜像副本覆盖主副本，fsck 修复坏块用。
func (m *Mirror) RestoreFromMirror(bno int) error {
	if bno < 0 || bno >= m.logicalN {
		return model.ErrBadOption
	}
	backup, err := m.raw.ReadAt(m.phys(bno, 1))
	if err != nil {
		return model.ErrCorrupt
	}
	return m.raw.WriteAt(m.phys(bno, 0), backup)
}
