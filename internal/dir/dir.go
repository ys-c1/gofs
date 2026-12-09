// Package dir 维护目录项与路径解析。
package dir

import (
	"strings"

	"gofs/internal/model"
)

// Entry 是目录项。
type Entry struct {
	Path  string
	Inode int
}

// Table 是目录表。
type Table struct {
	m map[string]int
}

// New 建目录表，根目录固定为 inode 0。
func New() *Table { return &Table{m: map[string]int{"/": 0}} }

// Link 增加目录项，父目录必须存在。
func (t *Table) Link(path string, inode int) error {
	if !strings.HasPrefix(path, "/") || path == "/" || inode < 0 {
		return model.ErrBadOption
	}
	parent := t.Parent(path)
	if _, ok := t.m[parent]; !ok {
		return model.ErrNotFound
	}
	t.m[path] = inode
	return nil
}

// Lookup 解析路径。
func (t *Table) Lookup(path string) (int, error) {
	if v, ok := t.m[path]; ok {
		return v, nil
	}
	return 0, model.ErrNotFound
}

// Parent 返回父目录。
func (t *Table) Parent(path string) string {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "/"
	}
	return path[:i]
}

// Len 返回目录项数。
func (t *Table) Len() int { return len(t.m) }
