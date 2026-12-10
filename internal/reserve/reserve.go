// Package reserve 管理文件系统的预留空间。
//
// 两级空间模型（事故复盘对应的修复点）：
//
//   - 总量 total 中划出 pool 字节作为预留池，只供紧急（critical）写入使用；
//   - 普通（critical=false）写入的可用量是 total-used-pool，即使在 5%、1%
//     等极限边界上，准入判断也在同一把锁内完成，普通写入任何并发时序下都不可能
//     动用预留；
//   - 紧急（critical=true）写入的可用量是 total-used，可以使用预留池，保证
//     事故中的 300 次紧急写入在预留完好时全部成功。
//
// Pool 的所有方法都由内部互斥锁保护，可被多个 goroutine 并发调用；
// “判断余量 + 记账”是同一个临界区，不存在 TOCTOU 窗口。
package reserve

import (
	"sync"

	"gofs/internal/model"
)

// Pool 是预留池（空间记账器）。零值不可用，请用 New 构造。
type Pool struct {
	mu    sync.Mutex
	total int64
	used  int64
	pool  int64
}

// New 建池，pool 为预留量，必须满足 0 <= pool <= total。
func New(total, pool int64) (*Pool, error) {
	if total <= 0 || pool < 0 || pool > total {
		return nil, model.ErrBadOption
	}
	return &Pool{total: total, pool: pool}, nil
}

// Take 申请 n 字节空间。
// 普通申请不能用预留量；紧急申请可以使用预留量。
// 申请被拒（参数非法或空间不足）时不记账。
func (p *Pool) Take(n int64, critical bool) error {
	if n <= 0 {
		return model.ErrBadOption
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.chargeLocked(n, critical)
}

// Replace 把某个对象的旧占用 oldN 替换为新占用 newN，按净增量
// delta=newN-oldN 做准入与记账：
//
//   - delta > 0 时按 delta 申请，规则与 Take 完全一致（普通申请不得动用预留）；
//   - delta <= 0 时直接归还 -delta，不会把 used 减成负数。
//
// 用于同一键被反复覆写的场景：若先按新大小全额 Take 再归还旧大小，
// 在 1% 边界上会出现“明明净增长很小却被误拒”的假空间不足。
func (p *Pool) Replace(oldN, newN int64, critical bool) error {
	if oldN < 0 || newN < 0 {
		return model.ErrBadOption
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if delta := newN - oldN; delta > 0 {
		return p.chargeLocked(delta, critical)
	} else if delta < 0 {
		p.releaseLocked(-delta)
	}
	return nil
}

// chargeLocked 执行准入并记账，调用方必须持有 p.mu。
func (p *Pool) chargeLocked(n int64, critical bool) error {
	avail := p.total - p.used
	if !critical {
		avail -= p.pool
	}
	if n > avail {
		return model.ErrNoSpace
	}
	p.used += n
	return nil
}

// Release 归还空间，归还量超过已用量时钳到 0。
func (p *Pool) Release(n int64) {
	if n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(n)
}

func (p *Pool) releaseLocked(n int64) {
	if p.used <= n {
		p.used = 0
		return
	}
	p.used -= n
}

// Total 返回容量总量。
func (p *Pool) Total() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// Reserved 返回预留量。
func (p *Pool) Reserved() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pool
}

// Used 返回当前已用字节数。
func (p *Pool) Used() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.used
}

// FreeNormal 返回普通申请可用空间（不含预留，结果钳到 0）。
func (p *Pool) FreeNormal() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.total - p.used - p.pool
	if n < 0 {
		return 0
	}
	return n
}

// FreeCritical 返回含预留在内的全部可用空间。
func (p *Pool) FreeCritical() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total - p.used
}

// Snapshot 是一次原子的空间读数，监控/统计应直接使用它，
// 避免分别读取多个字段时拼出过期或自相矛盾的“可用空间”。
type Snapshot struct {
	Total        int64 // 容量总量
	Reserved     int64 // 预留量
	Used         int64 // 已用
	FreeNormal   int64 // 普通写入可用（Total-Used-Reserved，钳到 0）
	FreeCritical int64 // 全部可用（Total-Used，含预留）
}

// Snapshot 返回当前空间的一致快照。
func (p *Pool) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	freeNormal := p.total - p.used - p.pool
	if freeNormal < 0 {
		freeNormal = 0
	}
	return Snapshot{
		Total:        p.total,
		Reserved:     p.pool,
		Used:         p.used,
		FreeNormal:   freeNormal,
		FreeCritical: p.total - p.used,
	}
}
