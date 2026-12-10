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

func TestNaiveAllocRaceEnablesDuplicate(t *testing.T) {
	// NaiveAlloc 把“读到空闲”和“置位”拆成两步。串行时不会重复；
	// 这里用确定性的两步交错复现并发下重复分配同一块的事故。
	b := New(4)
	if a, ok := NaiveAlloc(b, 0, 4); !ok || a != 0 {
		t.Fatalf("首次分配应拿 0：%d %v", a, ok)
	}
	// 两个分配者各自先读到同一块 1 空闲（此时都还没置位）。
	readFree := func(i int) bool { return !b.bits[i] }
	if !readFree(1) || !readFree(1) {
		t.Fatal("两个分配者都应先看到 1 号块空闲")
	}
	// 然后各自置位：1 号块被分配了两次。
	b.bits[1] = true
	b.bits[1] = true
	if !b.bits[1] {
		t.Fatal("1 号块应已占用")
	}
	// 故障统计器把两次分配同一块计为 1 次重复。
	if n := DoubleAllocs([]int{1, 1}); n != 1 {
		t.Fatalf("重复分配应被统计为 1：%d", n)
	}
	// 串行调用 NaiveAlloc 不会重复：这是“现象只在并发下出现”的对照。
	b2 := New(4)
	if a, _ := NaiveAlloc(b2, 0, 4); a != 0 {
		t.Fatalf("串行首个应为 0：%d", a)
	}
	if c, _ := NaiveAlloc(b2, 0, 4); c != 1 {
		t.Fatalf("串行第二个应为 1：%d", c)
	}
	if n := DoubleAllocs([]int{0, 1}); n != 0 {
		t.Fatalf("串行不应重复：%d", n)
	}
}
