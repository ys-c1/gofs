// Package dircache 做目录项缓存与失效。
//
// 缓存项按“路径 → (节点号, 目录版本)”保存。目录每次变更都会让版本加一，
// 失效和填充都必须据版本判断先后：
//
//   - 失效（Invalidate）把路径的清空版本水位推进到 newVer，并删除版本
//     比它旧的缓存项；水位在路径上留作墓碑。
//   - 填充（Fill）只接受版本不低于水位的项，且不覆盖版本更高的项。
//
// 这样“先读到旧值、后完成填充”的迟到写入不会在失效之后把旧节点号重新
// 写回缓存——这正是同名新项建立后仍读到旧节点号的根因。墓碑只按路径
// 保存，不随版本数增长；路径被彻底删除时可调用 Forget 回收。
package dircache

import (
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

// state 是一个路径的缓存状态。
//
// has 为 true 时 ino/ver 是有效的缓存项，此时 mark 不使用：迟到的低版本
// 填充会被 ver 比较挡掉。has 为 false 时 mark 是最近一次失效留下的水位
// （墓碑），版本小于 mark 的迟到填充一律丢弃。
type state struct {
	ino  int
	ver  int
	mark int
	has  bool
}

// Cache 是带版本的目录项缓存，可并发使用。
type Cache struct {
	mu     sync.RWMutex
	states map[string]state
	hits   atomic.Int64
	miss   atomic.Int64
}

// New 建缓存。
func New() *Cache { return &Cache{states: map[string]state{}} }

// Lookup 命中返回节点号。失效之后的路径在重新填充前一律不命中，
// 调用方应回源读取最新目录项。
func (c *Cache) Lookup(path string) (int, bool) {
	c.mu.RLock()
	s, ok := c.states[path]
	hit := ok && s.has
	ino := s.ino
	c.mu.RUnlock()
	if hit {
		c.hits.Add(1)
		return ino, true
	}
	c.miss.Add(1)
	return 0, false
}

// Fill 填充缓存并记录版本。
//
// 迟到的旧版本填充会被忽略：版本低于已缓存项、或低于失效水位的填充
// 不会覆盖、也不会重新插入旧值。同版本同节点号的重复填充是幂等的；
// 同版本不同节点号（来源不一致）以后到的填充为准。
func (c *Cache) Fill(path string, ino, ver int) error {
	if path == "" || ino < 0 || ver < 0 {
		return model.ErrBadOption
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.states[path]; ok {
		if s.has {
			if ver < s.ver {
				return nil // 迟到旧版本，不能覆盖更新的缓存项
			}
			if ver == s.ver && ino == s.ino {
				return nil // 幂等
			}
		} else if ver < s.mark {
			return nil // 落在失效水位之下，绝不能复活旧值
		}
	}
	c.states[path] = state{ino: ino, ver: ver, has: true}
	return nil
}

// Invalidate 按版本失效，旧版本不覆盖新内容。
//
// 返回是否真的移除了一个缓存项。即便当前没有缓存项，失效也会推进该路径
// 的版本水位，挡住正在途中的旧版本填充。
func (c *Cache) Invalidate(path string, newVer int) bool {
	if path == "" || newVer < 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.states[path]
	if ok && s.has && s.ver < newVer {
		c.states[path] = state{mark: newVer}
		return true
	}
	if ok && s.has {
		// 缓存项已经比这次失效更新，无需清空。
		return false
	}
	// 无有效缓存项：只推进水位，挡住迟到的旧填充。
	if newVer > s.mark {
		s.mark = newVer
		c.states[path] = s
	}
	return false
}

// Forget 丢弃路径上的全部缓存状态（含失效水位），在路径被删除后调用，
// 使长期运行下墓碑数量只与活跃路径数相关。
func (c *Cache) Forget(path string) {
	c.mu.Lock()
	delete(c.states, path)
	c.mu.Unlock()
}

// Len 返回当前有效缓存项数（不含失效墓碑）。
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n := 0
	for _, s := range c.states {
		if s.has {
			n++
		}
	}
	return n
}

// Stats 返回命中与未命中次数。计数原子更新，并发下每个查询恰好计一次。
func (c *Cache) Stats() (int, int) {
	return int(c.hits.Load()), int(c.miss.Load())
}
