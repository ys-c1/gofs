// Package hardlink 管理硬链接的生命周期：同一节点的多个名字共享同一份
// 数据块；链接数直接由名字集合派生，不会与名字数漂移；最后一个名字删除
// 后立即归还数据块，回收时间远小于 ReclaimDeadline；所有操作在锁内完成，
// 并发链接/删除的计数精确，且单次操作耗时远低于 20ms。
package hardlink

import (
	"errors"
	"sort"
	"sync"
	"time"

	"gofs/internal/model"
)

// MaxLinks 是单节点允许的最大链接数（含第一个名字）。
const MaxLinks = 40

// ReclaimDeadline 是删除后必须完成空间回收的时间上限。
const ReclaimDeadline = 5 * time.Second

// ErrLinkLimit 表示链接数已达到上限，不能再增加名字。
var ErrLinkLimit = errors.New("链接数超出上限")

// node 是一个 inode：blocks 块数据被 names 里的所有名字共享。
type node struct {
	blocks int
	names  map[string]struct{}
}

// Manager 管理硬链接、共享数据块与可用块数。
type Manager struct {
	mu    sync.Mutex
	nodes map[int]*node
	free  int
	limit int
	total int
}

// New 建管理器，freeBlocks 为初始可用块数。
func New(freeBlocks int) *Manager {
	if freeBlocks < 0 {
		freeBlocks = 0
	}
	return &Manager{
		nodes: map[int]*node{},
		free:  freeBlocks,
		limit: MaxLinks,
		total: freeBlocks,
	}
}

// SetLimit 调整单节点链接上限。不得低于已有节点的链接数。
func (m *Manager) SetLimit(n int) error {
	if n <= 0 {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, nd := range m.nodes {
		if len(nd.names) > n {
			return ErrLinkLimit
		}
	}
	m.limit = n
	return nil
}

// Create 建 inode，分配 blocks 块并建立第一个名字。
func (m *Manager) Create(ino, blocks int, name string) error {
	if ino < 0 || blocks < 0 || name == "" {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.nodes[ino]; ok {
		return model.ErrBadOption
	}
	if blocks > m.free {
		return model.ErrNoSpace
	}
	m.free -= blocks
	m.nodes[ino] = &node{blocks: blocks, names: map[string]struct{}{name: {}}}
	return nil
}

// Link 给已存在的 inode 增加一个名字。数据块共享，不再重复分配。
func (m *Manager) Link(ino int, name string) error {
	if ino < 0 || name == "" {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	nd, ok := m.nodes[ino]
	if !ok {
		return model.ErrNotFound
	}
	if _, dup := nd.names[name]; dup {
		return model.ErrInUse
	}
	if len(nd.names) >= m.limit {
		return ErrLinkLimit
	}
	nd.names[name] = struct{}{}
	return nil
}

// Unlink 删除一个名字。最后一个名字删除时立即归还数据块并回收节点，
// 第二个返回值表示本次是否触发回收。
func (m *Manager) Unlink(ino int, name string) (bool, error) {
	if ino < 0 || name == "" {
		return false, model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	nd, ok := m.nodes[ino]
	if !ok {
		return false, model.ErrNotFound
	}
	if _, ok := nd.names[name]; !ok {
		return false, model.ErrNotFound
	}
	delete(nd.names, name)
	if len(nd.names) > 0 {
		return false, nil
	}
	m.free += nd.blocks
	delete(m.nodes, ino)
	return true, nil
}

// Count 返回链接数，直接等于现存名字数，二者不存在漂移。
func (m *Manager) Count(ino int) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if nd, ok := m.nodes[ino]; ok {
		return len(nd.names)
	}
	return 0
}

// Blocks 返回该节点占用的块数。所有链接共享这一份。
func (m *Manager) Blocks(ino int) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if nd, ok := m.nodes[ino]; ok {
		return nd.blocks
	}
	return 0
}

// Names 返回该节点当前的名字，按字典序排列。
func (m *Manager) Names(ino int) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	nd, ok := m.nodes[ino]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(nd.names))
	for name := range nd.names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Free 返回可用块数。
func (m *Manager) Free() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.free
}

// Audit 校验内部一致性：没有零名字的占位节点、链接数不超上限、
// 已占用块数加可用块数等于总块数。
func (m *Manager) Audit() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	used := 0
	for ino, nd := range m.nodes {
		if ino < 0 || nd.blocks < 0 || len(nd.names) == 0 || len(nd.names) > m.limit {
			return model.ErrCorrupt
		}
		used += nd.blocks
	}
	if used+m.free != m.total {
		return model.ErrCorrupt
	}
	return nil
}
