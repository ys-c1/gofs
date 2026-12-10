// Package xattr 管理扩展属性。
//
// Store 以 inode 为键、属性名到属性值的 map 为值保存全部扩展属性。
// 计数一律由底层 map 的长度派生（Count/List），不存在独立计数器，
// 因此“计数”与“实际可读属性”永远一致；上限检查与写入在同一把写锁内
// 完成，并发设置时不会出现“返回成功但未落表”或计数虚高。
package xattr

import (
	"sort"
	"sync"

	"gofs/internal/model"
)

// Store 是属性表，零值即可使用（New 是推荐构造方式）。
type Store struct {
	// mu 保护 attrs 及其内部所有 map。读路径用 RLock 并发，写路径用 Lock 串行。
	mu    sync.RWMutex
	attrs map[int]map[string][]byte
}

// New 建表。
func New() *Store {
	return &Store{attrs: make(map[int]map[string][]byte)}
}

// Set 写属性，单节点最多 max 个不同的键。
//
// 语义：
//   - ino<0、key 为空或 val 为空返回 model.ErrBadOption；
//   - 键已存在时为覆盖写，不占用新名额，任何时候都允许；
//   - 键不存在且该节点已有 max 个属性时返回 model.ErrNoSpace，且不写入任何内容；
//   - max<=0 表示不限制数量（保留与旧调用方一致的语义）。
//
// 写入的值会被复制，调用方之后修改原切片不会影响表内数据。
func (s *Store) Set(ino int, key string, val []byte, max int) error {
	if ino < 0 || key == "" || len(val) == 0 {
		return model.ErrBadOption
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.attrs == nil {
		s.attrs = make(map[int]map[string][]byte)
	}
	m := s.attrs[ino]
	if m == nil {
		m = make(map[string][]byte)
		s.attrs[ino] = m
	}

	// 上限判定与插入在同一临界区：并发下只有恰好 max 个新键能通过，
	// 不会先放行再补计数，也不会出现第 max+1 个“成功但读不到”。
	if _, exists := m[key]; !exists && max > 0 && len(m) >= max {
		return model.ErrNoSpace
	}

	cp := make([]byte, len(val))
	copy(cp, val)
	m[key] = cp
	return nil
}

// Get 读属性，返回值的副本；键或节点不存在返回 model.ErrNotFound。
func (s *Store) Get(ino int, key string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m := s.attrs[ino]
	if m == nil {
		return nil, model.ErrNotFound
	}
	v, ok := m[key]
	if !ok {
		return nil, model.ErrNotFound
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out, nil
}

// Remove 删属性；键或节点不存在返回 model.ErrNotFound。
// 节点属性清空后会回收该节点的内层 map，避免长期运行留下空表。
func (s *Store) Remove(ino int, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.attrs[ino]
	if m == nil {
		return model.ErrNotFound
	}
	if _, ok := m[key]; !ok {
		return model.ErrNotFound
	}
	delete(m, key)
	if len(m) == 0 {
		delete(s.attrs, ino)
	}
	return nil
}

// Count 返回节点当前实际属性数，恒等于 List 的长度。
func (s *Store) Count(ino int) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.attrs[ino])
}

// List 返回节点全部属性名，按字典序排序；无属性时返回 nil。
// 排序保证结果确定，便于调用方核对“计数与实际一致”。
func (s *Store) List(ino int) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m := s.attrs[ino]
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
