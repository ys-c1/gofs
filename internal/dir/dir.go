// Package dir 维护目录项与路径解析。
//
// 旧实现是“裸 map + 先查后写”，并发下 map 本身可能 panic，且“检查
// 同名 + 插入”不是原子的。现在 Table 用一把 RWMutex 保护扁平路径表：
// 所有方法并发安全；Link/Create/Unlink 在写临界区内完成检查与变更，
// Create 的“同名拒绝”与插入原子生效。路径仍是绝对路径 -> inode 的扁平
// 命名表（父目录存在性校验沿用骨架语义），路径字符串切分/规范化属于
// internal/path 模块的职责。
package dir

import (
	"sort"
	"strings"
	"sync"

	"gofs/internal/model"
)

// Entry 是目录项。
type Entry struct {
	Path  string
	Inode int
}

// Table 是并发安全的目录表，根目录固定为 inode 0。
type Table struct {
	mu sync.RWMutex
	m  map[string]int
}

// New 建目录表，根目录固定为 inode 0。
func New() *Table { return &Table{m: map[string]int{"/": 0}} }

// Link 增加目录项，父目录必须存在。路径已存在时按旧骨架语义覆盖其
// inode（需要“同名不得重复创建”请用 Create）。
func (t *Table) Link(path string, inode int) error {
	if !strings.HasPrefix(path, "/") || path == "/" || inode < 0 {
		return model.ErrBadOption
	}
	parent := t.Parent(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.m[parent]; !ok {
		return model.ErrNotFound
	}
	t.m[path] = inode
	return nil
}

// Create 以独占方式建立目录项：名字已存在返回 model.ErrExist 且不做任何
// 修改；父目录必须存在，否则返回 model.ErrNotFound。检查与插入在同一
// 把写锁临界区内，并发同名创建恰有一个成功。
func (t *Table) Create(path string, inode int) error {
	if !strings.HasPrefix(path, "/") || path == "/" || inode < 0 {
		return model.ErrBadOption
	}
	parent := t.Parent(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.m[parent]; !ok {
		return model.ErrNotFound
	}
	if _, ok := t.m[path]; ok {
		return model.ErrExist
	}
	t.m[path] = inode
	return nil
}

// Unlink 删除目录项。名字不存在返回 model.ErrNotFound；根 "/" 不允许删除。
func (t *Table) Unlink(path string) error {
	if path == "/" || !strings.HasPrefix(path, "/") {
		return model.ErrBadOption
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.m[path]; !ok {
		return model.ErrNotFound
	}
	delete(t.m, path)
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

// Parent 返回父目录。该函数是纯字符串操作，与旧实现保持一致。
func (t *Table) Parent(path string) string {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "/"
	}
	return path[:i]
}

// Len 返回目录项数（含根 "/"）。
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.m)
}

// Count 返回不含根的目录项数。
func (t *Table) Count() int { return t.Len() - 1 }

// Snapshot 返回全表目录项的一致性快照，按 Path 排序。
func (t *Table) Snapshot() []Entry {
	t.mu.RLock()
	out := make([]Entry, 0, len(t.m))
	for p, ino := range t.m {
		out = append(out, Entry{Path: p, Inode: ino})
	}
	t.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
