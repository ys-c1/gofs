package truncate

import (
	"sync"

	"gofs/internal/model"
)

// BlockStore 是截断引擎需要的块读写能力。
// internal/block.Mem 的方法签名与本接口完全一致，可直接传入带 CRC 校验的
// 内存块设备；验收场景默认用 SparseStore 表示 8GB 逻辑设备。
type BlockStore interface {
	Read(bno int) ([]byte, error)
	Write(bno int, data []byte) error
}

// SparseStore 是只保存被写过块的线程安全稀疏块设备。
//
// 8GB/4K 的文件有两百万个块，但截断路径只操作元数据，保留的 1MB 前缀只有
// 256 个块需要真实内容。用 map 按需存放块，使 8GB 场景的进程内存只包含
// 元数据与少量已写块，而不是真的分配 8GB。
type SparseStore struct {
	mu     sync.RWMutex
	bs     int
	blocks map[int][]byte
}

// NewSparseStore 建块大小为 blockSize 的稀疏设备。
func NewSparseStore(blockSize int) *SparseStore {
	if blockSize <= 0 {
		blockSize = 4096
	}
	return &SparseStore{bs: blockSize, blocks: map[int][]byte{}}
}

// BlockSize 返回块大小。
func (s *SparseStore) BlockSize() int { return s.bs }

// Write 写一块，数据长度必须等于块大小；写入的是副本。
func (s *SparseStore) Write(bno int, data []byte) error {
	if bno < 0 || len(data) != s.bs {
		return model.ErrBadOption
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := append([]byte(nil), data...)
	s.blocks[bno] = cp
	return nil
}

// Read 读一块，返回副本；从未写过的块返回 model.ErrNotFound。
func (s *SparseStore) Read(bno int) ([]byte, error) {
	s.mu.RLock()
	b, ok := s.blocks[bno]
	s.mu.RUnlock()
	if !ok {
		return nil, model.ErrNotFound
	}
	return append([]byte(nil), b...), nil
}

// Has 报告块是否已物化。
func (s *SparseStore) Has(bno int) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.blocks[bno]
	return ok
}

// StoredBlocks 返回已物化块数。
func (s *SparseStore) StoredBlocks() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.blocks)
}

// CountingStore 包装一个 BlockStore，统计截断期间的数据块读写次数。
// 区间级截断的目标是零数据块 I/O（非对齐尾块的清零最多一次读+一次写）。
type CountingStore struct {
	inner BlockStore

	mu     sync.Mutex
	Reads  int64
	Writes int64
}

// NewCountingStore 包装底层设备。
func NewCountingStore(inner BlockStore) *CountingStore {
	return &CountingStore{inner: inner}
}

// Read 计数后转发。
func (c *CountingStore) Read(bno int) ([]byte, error) {
	c.mu.Lock()
	c.Reads++
	c.mu.Unlock()
	return c.inner.Read(bno)
}

// Write 计数后转发。
func (c *CountingStore) Write(bno int, data []byte) error {
	c.mu.Lock()
	c.Writes++
	c.mu.Unlock()
	return c.inner.Write(bno, data)
}

// Snapshot 返回自包装以来的读、写次数。
func (c *CountingStore) Snapshot() (reads, writes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Reads, c.Writes
}

// Reset 清零计数。
func (c *CountingStore) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Reads, c.Writes = 0, 0
}
