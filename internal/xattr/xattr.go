// Package xattr 管理扩展属性。
package xattr

import "gofs/internal/model"

// Store 是属性表。
type Store struct {
	attrs map[int]map[string][]byte
}

// New 建表。
func New() *Store { return &Store{attrs: map[int]map[string][]byte{}} }

// Set 写属性，单节点最多 max 个。
func (s *Store) Set(ino int, key string, val []byte, max int) error {
	if ino < 0 || key == "" || len(val) == 0 {
		return model.ErrBadOption
	}
	m, ok := s.attrs[ino]
	if !ok {
		m = map[string][]byte{}
		s.attrs[ino] = m
	}
	if _, exists := m[key]; !exists && max > 0 && len(m) >= max {
		return model.ErrNoSpace
	}
	m[key] = append([]byte(nil), val...)
	return nil
}

// Get 读属性。
func (s *Store) Get(ino int, key string) ([]byte, error) {
	m, ok := s.attrs[ino]
	if !ok {
		return nil, model.ErrNotFound
	}
	v, ok := m[key]
	if !ok {
		return nil, model.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

// Remove 删属性。
func (s *Store) Remove(ino int, key string) error {
	m, ok := s.attrs[ino]
	if !ok {
		return model.ErrNotFound
	}
	if _, ok := m[key]; !ok {
		return model.ErrNotFound
	}
	delete(m, key)
	return nil
}

// Count 返回节点属性数。
func (s *Store) Count(ino int) int { return len(s.attrs[ino]) }
