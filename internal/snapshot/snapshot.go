// Package snapshot 做只读快照与写时复制计数。
package snapshot

import "gofs/internal/model"

// Node 是可被快照引用的数据块。
type Node struct {
	ID   int
	Refs int
	COW  bool
}

// Table 管理引用。
type Table struct {
	nodes map[int]*Node
}

// New 建表。
func New() *Table { return &Table{nodes: map[int]*Node{}} }

// Create 建节点。
func (t *Table) Create(id int) error {
	if id < 0 {
		return model.ErrBadOption
	}
	if _, ok := t.nodes[id]; ok {
		return model.ErrBadOption
	}
	t.nodes[id] = &Node{ID: id, Refs: 1}
	return nil
}

// Clone 增加引用并标记写时复制。
func (t *Table) Clone(id int) error {
	n, ok := t.nodes[id]
	if !ok {
		return model.ErrNotFound
	}
	n.Refs++
	if n.Refs > 1 {
		n.COW = true
	}
	return nil
}

// Write 写入前判断是否需要复制，返回是否需要新块。
func (t *Table) Write(id int) (bool, error) {
	n, ok := t.nodes[id]
	if !ok {
		return false, model.ErrNotFound
	}
	if n.COW && n.Refs > 1 {
		n.Refs--
		return true, nil
	}
	return false, nil
}

// Refs 返回引用数。
func (t *Table) Refs(id int) int {
	if n, ok := t.nodes[id]; ok {
		return n.Refs
	}
	return 0
}
