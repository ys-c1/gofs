package inodecache

import "testing"

func TestEvict(t *testing.T) {
	c := New(2)
	c.Put(&Node{ID: 1, Size: 10})
	c.Put(&Node{ID: 2, Size: 20})
	_, _ = c.Get(1)
	_, _ = c.Get(1)
	victim, evicted := c.Put(&Node{ID: 3, Size: 30})
	if !evicted || victim != 2 {
		t.Fatalf("应淘汰使用最少的 2：%d %v", victim, evicted)
	}
	if c.Len() != 2 {
		t.Fatalf("容量应为 2：%d", c.Len())
	}
	c.Put(&Node{ID: 1, Size: 99})
	if n, _ := c.Get(1); n.Size != 99 {
		t.Fatalf("重复写入应更新：%d", n.Size)
	}
}
