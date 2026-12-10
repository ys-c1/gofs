// Package rename 做原子改名与跨目录约束。
package rename

import "gofs/internal/model"

// Tree 是目录表。
type Tree struct {
	entries map[string]int
}

// New 建树，根为 0。
func New() *Tree { return &Tree{entries: map[string]int{"/": 0}} }

// Create 建目录项。
func (t *Tree) Create(path string, ino int) error {
	if path == "/" || ino < 0 {
		return model.ErrBadOption
	}
	if _, ok := t.entries[path]; ok {
		return model.ErrBadOption
	}
	t.entries[path] = ino
	return nil
}

// Rename 改名：目标存在时要求显式覆盖。
func (t *Tree) Rename(from, to string, overwrite bool) error {
	ino, ok := t.entries[from]
	if !ok {
		return model.ErrNotFound
	}
	if from == to {
		return nil
	}
	if _, exists := t.entries[to]; exists && !overwrite {
		return model.ErrInUse
	}
	if t.isDir(to) && t.isDir(from) {
		return model.ErrInUse
	}
	delete(t.entries, from)
	t.entries[to] = ino
	return nil
}

func (t *Tree) isDir(p string) bool {
	for k := range t.entries {
		if len(k) > len(p) && k[:len(p)+1] == p+"/" {
			return true
		}
	}
	return false
}

// Lookup 查节点号。
func (t *Tree) Lookup(p string) (int, bool) {
	ino, ok := t.entries[p]
	return ino, ok
}
