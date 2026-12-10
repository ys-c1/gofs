// Package quota 按目录记账并限制用量。
package quota

import "gofs/internal/model"

// Manager 记录目录用量。
type Manager struct {
	limits map[string]int64
	used   map[string]int64
}

// New 建管理器。
func New() *Manager {
	return &Manager{limits: map[string]int64{}, used: map[string]int64{}}
}

// SetLimit 设置目录上限，0 表示不限。
func (m *Manager) SetLimit(dir string, limit int64) error {
	if dir == "" || limit < 0 {
		return model.ErrBadOption
	}
	m.limits[dir] = limit
	return nil
}

// Charge 记一笔用量，超额返回 ErrNoSpace 且不记账。
func (m *Manager) Charge(dir string, n int64) error {
	if dir == "" || n < 0 {
		return model.ErrBadOption
	}
	limit, has := m.limits[dir]
	if has && limit > 0 && m.used[dir]+n > limit {
		return model.ErrNoSpace
	}
	m.used[dir] += n
	return nil
}

// Release 归还用量，不会低于零。
func (m *Manager) Release(dir string, n int64) {
	if n <= 0 {
		return
	}
	if m.used[dir] <= n {
		m.used[dir] = 0
		return
	}
	m.used[dir] -= n
}

// Used 返回目录用量。
func (m *Manager) Used(dir string) int64 { return m.used[dir] }
