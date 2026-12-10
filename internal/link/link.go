// Package link 管理硬链接计数。
package link

import (
	"sync"

	"gofs/internal/model"
)

// Table 是链接计数表。所有操作在锁内完成，并发下不会丢失更新。
type Table struct {
	mu   sync.Mutex
	refs map[int]int
}

// New 建表。
func New() *Table { return &Table{refs: map[int]int{}} }

// Create 建一个 inode 并置计数为 1。
func (t *Table) Create(ino int) error {
	if ino < 0 {
		return model.ErrBadOption
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.refs[ino]; ok {
		return model.ErrBadOption
	}
	t.refs[ino] = 1
	return nil
}

// Link 增加链接。
func (t *Table) Link(ino int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.refs[ino]; !ok {
		return model.ErrNotFound
	}
	t.refs[ino]++
	return nil
}

// Unlink 减少链接，归零返回 true 表示可回收。
func (t *Table) Unlink(ino int) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, ok := t.refs[ino]
	if !ok {
		return false, model.ErrNotFound
	}
	n--
	if n <= 0 {
		delete(t.refs, ino)
		return true, nil
	}
	t.refs[ino] = n
	return false, nil
}

// Count 返回链接数。
func (t *Table) Count(ino int) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refs[ino]
}
