package truncate

import (
	"sync"
	"sync/atomic"

	"gofs/internal/bitmap"
	"gofs/internal/model"
)

// BlockPool 是物理块分配与回收的记账接口。截断引擎只依赖这三个操作，
// 因此测试可以用内存假实现，生产路径用 BitmapPool。
type BlockPool interface {
	// Alloc 分配 n 个连续块并置位，返回起始物理块号。
	Alloc(n int) (int, error)
	// Free 归还 [start, start+n)，返回区间内实际从“已用”变为“空闲”的块数。
	Free(start, n int) (int, error)
	// Used 返回当前已用块数（回收计数的权威口径）。
	Used() int
}

// BitmapPool 用仓库的 bitmap.Bitmap 做精确记账。
//
// bitmap.Bitmap 自身不带锁，而并发截断会从多个文件同时归还区间；
// 这里用一把互斥锁把 Alloc/Free/Used 串行化，并把区间清位改成批量字操作，
// 保证“回收计数正确”：每个被删 Extent 的物理区间恰好清一次，
// 实际清位数由位图返回，不凭区间长度想当然。
type BitmapPool struct {
	mu sync.Mutex
	bm *bitmap.Bitmap

	freeCalls  atomic.Int64
	freedTotal atomic.Int64
	allocCalls atomic.Int64
	allocTotal atomic.Int64
}

// NewBitmapPool 包装已有位图。
func NewBitmapPool(bm *bitmap.Bitmap) *BitmapPool {
	if bm == nil {
		bm = bitmap.New(1)
	}
	return &BitmapPool{bm: bm}
}

// Bitmap 返回底层位图（场景构造时批量置位用，并发使用前完成布局）。
func (p *BitmapPool) Bitmap() *bitmap.Bitmap { return p.bm }

// Alloc 找一段连续空闲块，批量置位后返回起点。
func (p *BitmapPool) Alloc(n int) (int, error) {
	if n <= 0 {
		return 0, model.ErrBadOption
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	start, err := p.bm.FindRun(n)
	if err != nil {
		return 0, err
	}
	changed, err := p.bm.SetRange(start, n)
	if err != nil {
		return 0, err
	}
	p.allocCalls.Add(1)
	p.allocTotal.Add(int64(changed))
	return start, nil
}

// Free 批量清位并返回实际释放块数。
func (p *BitmapPool) Free(start, n int) (int, error) {
	if n <= 0 {
		return 0, model.ErrBadOption
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	changed, err := p.bm.ClearRange(start, n)
	if err != nil {
		return 0, err
	}
	p.freeCalls.Add(1)
	p.freedTotal.Add(int64(changed))
	return changed, nil
}

// Used 返回位图已用块数。
func (p *BitmapPool) Used() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bm.Used()
}

// FreeCalls 返回区间级归还调用次数（应等于被删 Extent 数，而非块数）。
func (p *BitmapPool) FreeCalls() int64 { return p.freeCalls.Load() }

// FreedTotal 返回累计实际清位块数。
func (p *BitmapPool) FreedTotal() int64 { return p.freedTotal.Load() }

// AllocCalls 返回分配调用次数。
func (p *BitmapPool) AllocCalls() int64 { return p.allocCalls.Load() }

// AllocTotal 返回累计分配块数。
func (p *BitmapPool) AllocTotal() int64 { return p.allocTotal.Load() }
