// Package dir 维护并发安全的目录项与路径解析。
package dir

import (
	"strings"
	"sync"

	"gofs/internal/model"
)

// Entry 是目录项。
type Entry struct {
	Path  string
	Inode int
}

// Table 是目录表。
type Table struct {
	mu sync.RWMutex
	m  map[string]int
}

// New 建目录表，根目录固定为 inode 0。
func New() *Table { return &Table{m: map[string]int{"/": 0}} }

// Link 增加目录项，父目录必须存在。
func (t *Table) Link(path string, inode int) error {
	if !strings.HasPrefix(path, "/") || path == "/" || inode < 0 {
		return model.ErrBadOption
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	parent := Parent(path)
	if _, ok := t.m[parent]; !ok {
		return model.ErrNotFound
	}
	t.m[path] = inode
	return nil
}

// Lookup 解析路径。
func (t *Table) Lookup(path string) (int, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if v, ok := t.m[path]; ok {
		return v, nil
	}
	return 0, model.ErrNotFound
}

// Unlink 删除目录项，不存在返回 ErrNotFound。
func (t *Table) Unlink(path string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.m[path]; !ok {
		return model.ErrNotFound
	}
	delete(t.m, path)
	return nil
}

// Snapshot 返回目录项副本，供一致性扫描使用。
func (t *Table) Snapshot() map[string]int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]int, len(t.m))
	for k, v := range t.m {
		out[k] = v
	}
	return out
}

// Parent 返回父目录。
func Parent(path string) string {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "/"
	}
	return path[:i]
}

// Len 返回目录项数。
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.m)
}
