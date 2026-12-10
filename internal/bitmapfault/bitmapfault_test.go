package bitmapfault

import "testing"

func TestDoubleAllocs(t *testing.T) {
	if n := DoubleAllocs([]int{0, 1, 1, 2, 2, 2}); n != 3 {
		t.Fatalf("重复分配应为 3：%d", n)
	}
	b := New(2)
	if ok, dup := b.Set(0); !ok || dup {
		t.Fatal("首次置位不应重复")
	}
	if ok, dup := b.Set(0); !ok || !dup {
		t.Fatal("二次置位应判重复")
	}
}
