package fs

import (
	"sync"
	"sync/atomic"
	"time"
)

// countedDevice 包装块设备，统计逻辑读/写次数（I/O 预算测量用）。
type countedDevice struct {
	reads  atomic.Int64
	writes atomic.Int64
	inner  blockDevice
}

func (c *countedDevice) Read(b int) ([]byte, error) {
	c.reads.Add(1)
	return c.inner.Read(b)
}

func (c *countedDevice) Write(b int, data []byte) error {
	c.writes.Add(1)
	return c.inner.Write(b, data)
}

func (c *countedDevice) ReadPrimaryRaw(b int) ([]byte, error) {
	c.reads.Add(1)
	return c.inner.ReadPrimaryRaw(b)
}

func (c *countedDevice) RestoreFromMirror(b int) error {
	return c.inner.RestoreFromMirror(b)
}

func (c *countedDevice) LogicalBlocks() int { return c.inner.LogicalBlocks() }

// slowDevice 给每次块读注入固定延迟，模拟真实块设备 I/O 主导的场景，
// 让墙钟耗时主要由块访问次数决定（与内存设备的纯 CPU 开销区分开）。
type slowDevice struct {
	mu      sync.Mutex
	inner   blockDevice
	latency time.Duration
	reads   int64
}

func (s *slowDevice) Read(b int) ([]byte, error) {
	time.Sleep(s.latency)
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	return s.inner.Read(b)
}

func (s *slowDevice) Write(b int, data []byte) error { return s.inner.Write(b, data) }

func (s *slowDevice) ReadPrimaryRaw(b int) ([]byte, error) {
	time.Sleep(s.latency)
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	return s.inner.ReadPrimaryRaw(b)
}

func (s *slowDevice) RestoreFromMirror(b int) error { return s.inner.RestoreFromMirror(b) }

func (s *slowDevice) LogicalBlocks() int { return s.inner.LogicalBlocks() }
