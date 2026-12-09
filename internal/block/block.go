// Package block 是带校验的块设备抽象。
package block

import (
	"hash/crc32"

	"gofs/internal/model"
)

// Device 是块设备。
type Device interface {
	Read(bno int) ([]byte, error)
	Write(bno int, data []byte) error
}

// Mem 是内存设备，每块带校验，读写都校验。
type Mem struct {
	data [][]byte
	sums []uint32
	size int
}

// NewMem 建设备，blocks 块，每块 size 字节。
func NewMem(blocks, size int) *Mem {
	if blocks <= 0 || size <= 0 {
		return &Mem{}
	}
	return &Mem{data: make([][]byte, blocks), sums: make([]uint32, blocks), size: size}
}

// Read 读一块。
func (m *Mem) Read(bno int) ([]byte, error) {
	if bno < 0 || bno >= len(m.data) || m.data[bno] == nil {
		return nil, model.ErrNotFound
	}
	if crc32.ChecksumIEEE(m.data[bno]) != m.sums[bno] {
		return nil, model.ErrCorrupt
	}
	return append([]byte(nil), m.data[bno]...), nil
}

// Write 写一块。
func (m *Mem) Write(bno int, data []byte) error {
	if bno < 0 || bno >= len(m.data) {
		return model.ErrBadOption
	}
	if len(data) != m.size {
		return model.ErrBadOption
	}
	m.data[bno] = append([]byte(nil), data...)
	m.sums[bno] = crc32.ChecksumIEEE(data)
	return nil
}

// Blocks 返回块数。
func (m *Mem) Blocks() int { return len(m.data) }
