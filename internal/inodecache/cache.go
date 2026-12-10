// Package inodecache 做节点缓存与淘汰。
package inodecache

// Node 是缓存项。
type Node struct {
	ID   int
	Size int64
	Uses int
}

// Cache 是定容缓存。
type Cache struct {
	cap   int
	nodes map[int]*Node
}

// New 建缓存。
func New(cap int) *Cache {
	if cap <= 0 {
		cap = 1
	}
	return &Cache{cap: cap, nodes: map[int]*Node{}}
}

// Get 命中则增加使用计数。
func (c *Cache) Get(id int) (*Node, bool) {
	if n, ok := c.nodes[id]; ok {
		n.Uses++
		return n, true
	}
	return nil, false
}

// Put 写入并在超容时淘汰使用最少的项，返回被淘汰的 id。
func (c *Cache) Put(n *Node) (int, bool) {
	if n == nil || n.ID < 0 {
		return 0, false
	}
	if old, ok := c.nodes[n.ID]; ok {
		old.Size = n.Size
		return 0, false
	}
	c.nodes[n.ID] = &Node{ID: n.ID, Size: n.Size, Uses: n.Uses}
	if len(c.nodes) <= c.cap {
		return 0, false
	}
	victim := -1
	for id, x := range c.nodes {
		if id == n.ID {
			continue
		}
		if victim < 0 || x.Uses < c.nodes[victim].Uses {
			victim = id
		}
	}
	if victim >= 0 {
		delete(c.nodes, victim)
		return victim, true
	}
	return 0, false
}

// Len 返回缓存条数。
func (c *Cache) Len() int { return len(c.nodes) }
