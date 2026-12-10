// Package inode 管理内存 inode 分配与引用计数（并发安全）。
package inode

import (
	"sync"

	"gofs/internal/model"
)

// Node 是 inode 记录。
type Node struct {
	ID    int
	Size  int64
	Refs  int
	InUse bool
}

// Table 是 inode 表。
type Table struct {
	mu    sync.Mutex
	nodes []Node
	used  int
}

// NewTable 建表。
func NewTable(n int) *Table {
	t := &Table{nodes: make([]Node, n)}
	for i := range t.nodes {
		t.nodes[i].ID = i
	}
	return t
}

// Alloc 分配一个空闲 inode，引用计数置 1。
func (t *Table) Alloc() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.nodes {
		if !t.nodes[i].InUse {
			t.nodes[i].InUse = true
			t.nodes[i].Refs = 1
			t.nodes[i].Size = 0
			t.used++
			return i, nil
		}
	}
	return 0, model.ErrNoSpace
}

// Grab 增加引用；Drop 减少引用，归零后释放。
func (t *Table) Grab(id int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return model.ErrNotFound
	}
	t.nodes[id].Refs++
	return nil
}

// Drop 减少引用。
func (t *Table) Drop(id int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return model.ErrNotFound
	}
	t.nodes[id].Refs--
	if t.nodes[id].Refs <= 0 {
		t.nodes[id].InUse = false
		t.nodes[id].Refs = 0
		t.nodes[id].Size = 0
		t.used--
	}
	return nil
}

// Get 返回副本；Used 返回已用数。
func (t *Table) Get(id int) (Node, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return Node{}, model.ErrNotFound
	}
	return t.nodes[id], nil
}

// Used 返回已用 inode 数。
func (t *Table) Used() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.used
}
