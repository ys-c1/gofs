package dircache

import "testing"

func TestCacheInvalidate(t *testing.T) {
	c := New()
	if err := c.Fill("/a", 3, 1); err != nil {
		t.Fatal(err)
	}
	if ino, ok := c.Lookup("/a"); !ok || ino != 3 {
		t.Fatalf("应命中：%d %v", ino, ok)
	}
	if c.Invalidate("/a", 1) {
		t.Fatal("同版本不应失效")
	}
	if !c.Invalidate("/a", 2) {
		t.Fatal("新版本应失效")
	}
	if _, ok := c.Lookup("/a"); ok {
		t.Fatal("失效后不应命中")
	}
	h, m := c.Stats()
	if h != 1 || m != 1 {
		t.Fatalf("统计不对：%d %d", h, m)
	}
}
