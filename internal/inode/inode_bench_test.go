package inode

import (
	"fmt"
	"sync/atomic"
	"testing"
)

// BenchmarkTableAllocDrop 单线程分配+回收的稳态开销。
func BenchmarkTableAllocDrop(b *testing.B) {
	tb := NewTable(b.N + 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id, err := tb.Alloc()
		if err != nil {
			b.Fatal(err)
		}
		if err := tb.Drop(id); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTableAllocDropParallel 并发分配+回收（锁竞争形态）。
func BenchmarkTableAllocDropParallel(b *testing.B) {
	tb := NewTable(1 << 20)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id, err := tb.Alloc()
			if err != nil {
				b.Fatal(err)
			}
			_ = tb.Drop(id)
		}
	})
}

// BenchmarkFSCreateDelete 端到端并发建删（含目录表与计数对账路径）。
// 每次创建都在同一迭代内删除，inode 池只承受在途并发量，1Mi 容量足够。
func BenchmarkFSCreateDelete(b *testing.B) {
	f := NewFS(1 << 20)
	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			path := fmt.Sprintf("/b-%d", seq.Add(1))
			if _, err := f.Create(path); err != nil {
				b.Fatal(err)
			}
			if err := f.Delete(path); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkFSLookup 预置文件后的并发读路径。
func BenchmarkFSLookup(b *testing.B) {
	const set = 4096
	f := NewFS(set + 1)
	for i := 0; i < set; i++ {
		if _, err := f.Create(fmt.Sprintf("/l-%d", i)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	var seq atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := seq.Add(1) % set
			if _, err := f.Lookup(fmt.Sprintf("/l-%d", i)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
