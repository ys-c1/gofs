// Package reserve 管理预留空间。
package reserve

import "gofs/internal/model"

// Pool 是预留池。
type Pool struct {
	total  int64
	used   int64
	pool   int64
}

// New 建池，pool 为预留量。
func New(total, pool int64) (*Pool, error) {
	if total <= 0 || pool < 0 || pool > total {
		return nil, model.ErrBadOption
	}
	return &Pool{total: total, pool: pool}, nil
}

// Take 申请空间，普通申请不能用预留量。
func (p *Pool) Take(n int64, critical bool) error {
	if n <= 0 {
		return model.ErrBadOption
	}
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

// Release 归还空间。
func (p *Pool) Release(n int64) {
	if n <= 0 {
		return
	}
	if p.used <= n {
		p.used = 0
		return
	}
	p.used -= n
}

// FreeNormal 返回普通申请可用空间。
func (p *Pool) FreeNormal() int64 {
	n := p.total - p.used - p.pool
	if n < 0 {
		return 0
	}
	return n
}

// FreeCritical 返回含预留的可用空间。
func (p *Pool) FreeCritical() int64 { return p.total - p.used }
