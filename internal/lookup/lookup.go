// Package lookup 做目录大表的哈希索引与冲突统计。
package lookup

import "gofs/internal/model"

// Entry 是目录项。
type Entry struct {
	Name  string
	Inode int
}

// Index 是哈希桶索引。
type Index struct {
	buckets map[int][]Entry
	size    int
}

// New 建索引，size 为桶数。
func New(size int) (*Index, error) {
	if size <= 0 {
		return nil, model.ErrBadOption
	}
	return &Index{buckets: map[int][]Entry{}, size: size}, nil
}

func (ix *Index) hash(name string) int {
	h := 0
	for _, c := range name {
		h = (h*31 + int(c)) % ix.size
	}
	return h
}

// Insert 插入，重名返回 ErrBadOption。
func (ix *Index) Insert(e Entry) error {
	if e.Name == "" || e.Inode < 0 {
		return model.ErrBadOption
	}
	b := ix.hash(e.Name)
	for _, x := range ix.buckets[b] {
		if x.Name == e.Name {
			return model.ErrBadOption
		}
	}
	ix.buckets[b] = append(ix.buckets[b], e)
	return nil
}

// Find 查找。
func (ix *Index) Find(name string) (int, error) {
	b := ix.hash(name)
	for _, x := range ix.buckets[b] {
		if x.Name == name {
			return x.Inode, nil
		}
	}
	return 0, model.ErrNotFound
}

// Longest 返回最长桶长度。
func (ix *Index) Longest() int {
	max := 0
	for _, b := range ix.buckets {
		if len(b) > max {
			max = len(b)
		}
	}
	return max
}
