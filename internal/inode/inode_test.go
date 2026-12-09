package inode

import (
	"testing"

	"gofs/internal/model"
)

func TestAllocGrabDrop(t *testing.T) {
	tb := NewTable(2)
	a, err := tb.Alloc()
	if err != nil {
		t.Fatal(err)
	}
	if err := tb.Grab(a); err != nil {
		t.Fatal(err)
	}
	if n, _ := tb.Get(a); n.Refs != 2 {
		t.Fatalf("引用应为 2：%d", n.Refs)
	}
	_ = tb.Drop(a)
	_ = tb.Drop(a)
	if _, err := tb.Get(a); err != model.ErrNotFound {
		t.Fatalf("应已释放：%v", err)
	}
	b, _ := tb.Alloc()
	c, _ := tb.Alloc()
	if b == c {
		t.Fatal("同时分配的 inode 不应相同")
	}
	if tb.Used() != 2 {
		t.Fatalf("已用应为 2，实为 %d", tb.Used())
	}
	if _, err := tb.Alloc(); err != model.ErrNoSpace {
		t.Fatalf("空间不足应报错：%v", err)
	}
}
