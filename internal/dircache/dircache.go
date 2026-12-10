// Package dircache 做目录项缓存与失效。
package dircache

import "gofs/internal/model"

// Cache 是带版本的目录项缓存。
type Cache struct {
	items map[string]int
	ver   map[string]int
	hits  int
	miss  int
}

// New 建缓存。
func New() *Cache { return &Cache{items: map[string]int{}, ver: map[string]int{}} }

// Lookup 命中返回节点号。
func (c *Cache) Lookup(path string) (int, bool) {
	if ino, ok := c.items[path]; ok {
		c.hits++
		return ino, true
	}
	c.miss++
	return 0, false
}

// Fill 填充缓存并记录版本。
func (c *Cache) Fill(path string, ino, ver int) error {
	if path == "" || ino < 0 || ver < 0 {
		return model.ErrBadOption
	}
	c.items[path] = ino
	c.ver[path] = ver
	return nil
}

// Invalidate 按版本失效，旧版本不覆盖新内容。
func (c *Cache) Invalidate(path string, newVer int) bool {
	v, ok := c.ver[path]
	if !ok {
		return false
	}
	if newVer <= v {
		return false
	}
	delete(c.items, path)
	delete(c.ver, path)
	return true
}

// Stats 返回命中与未命中次数。
func (c *Cache) Stats() (int, int) { return c.hits, c.miss }
