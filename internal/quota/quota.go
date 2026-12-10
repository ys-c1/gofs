// Package quota 按目录记账并限制用量。
//
// 所有方法均为并发安全：限额检查与记账在同一临界区内原子完成，
// 保证并发写入时用量绝不超限，拒绝的写入绝不记账。
package quota

import (
	"sync"

	"gofs/internal/model"
)

// Stats 是一个目录的记账统计。
type Stats struct {
	Requests int64 // Charge 调用中参数合法的请求总数
	Accepted int64 // 记账成功的请求数
	Rejected int64 // 因超限被拒绝的请求数
}

// entry 是单个目录的限额、用量与统计。
type entry struct {
	limit    int64
	used     int64
	requests int64
	accepted int64
	rejected int64
}

// Manager 记录目录用量。
type Manager struct {
	mu sync.Mutex
	// dirs 的访问以及各 entry 字段的读写全部由 mu 保护。
	dirs map[string]*entry
}

// New 建管理器。
func New() *Manager {
	return &Manager{dirs: map[string]*entry{}}
}

// getOrCreate 在持锁状态下取目录项，缺省则创建。
func (m *Manager) getOrCreate(dir string) *entry {
	e := m.dirs[dir]
	if e == nil {
		e = &entry{}
		m.dirs[dir] = e
	}
	return e
}

// SetLimit 设置目录上限，0 表示不限。
func (m *Manager) SetLimit(dir string, limit int64) error {
	if dir == "" || limit < 0 {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getOrCreate(dir).limit = limit
	return nil
}

// Charge 记一笔用量。
//
// 限额检查与记账在同一临界区内原子完成：超额时返回 ErrNoSpace
// 且用量与成功计数均不变，即被拒绝的写入绝不记账。
func (m *Manager) Charge(dir string, n int64) error {
	if dir == "" || n < 0 {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getOrCreate(dir)
	e.requests++
	if e.limit > 0 && e.used+n > e.limit {
		e.rejected++
		return model.ErrNoSpace
	}
	e.used += n
	e.accepted++
	return nil
}

// Release 归还用量，不会低于零。归还立即生效，后续 Charge 马上可见。
func (m *Manager) Release(dir string, n int64) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.dirs[dir]
	if e == nil {
		return
	}
	if e.used <= n {
		e.used = 0
		return
	}
	e.used -= n
}

// Used 返回目录用量。
func (m *Manager) Used(dir string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.dirs[dir]; e != nil {
		return e.used
	}
	return 0
}

// Limit 返回目录上限，未设置时返回 0（不限）。
func (m *Manager) Limit(dir string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.dirs[dir]; e != nil {
		return e.limit
	}
	return 0
}

// Stats 返回目录记账统计的副本。
func (m *Manager) Stats(dir string) Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.dirs[dir]; e != nil {
		return Stats{Requests: e.requests, Accepted: e.accepted, Rejected: e.rejected}
	}
	return Stats{}
}
