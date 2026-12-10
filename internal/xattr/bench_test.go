package xattr

import (
	"fmt"
	"sync/atomic"
	"testing"
)

// BenchmarkSet 测量上限内覆盖稳态下的写吞吐与分配。
func BenchmarkSet(b *testing.B) {
	s := New()
	const keys = 4096
	for i := 0; i < keys; i++ {
		_ = s.Set(1, fmt.Sprintf("k%04d", i), []byte("bench-value"), keys)
	}
	val := []byte("bench-value")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.Set(1, fmt.Sprintf("k%04d", i%keys), val, keys)
	}
}

// BenchmarkGet 测量读路径（RWMutex RLock + 复制）。
func BenchmarkGet(b *testing.B) {
	s := New()
	const keys = 4096
	for i := 0; i < keys; i++ {
		_ = s.Set(1, fmt.Sprintf("k%04d", i), []byte("bench-value"), keys)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = s.Get(1, fmt.Sprintf("k%04d", i%keys))
	}
}

// BenchmarkSetParallel 测量多 goroutine 竞争同一 Store 时的写性能。
func BenchmarkSetParallel(b *testing.B) {
	s := New()
	var n atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		v := []byte("bench-value")
		for pb.Next() {
			id := n.Add(1)
			_ = s.Set(1, fmt.Sprintf("hot-%06d", id%4096), v, 4096)
		}
	})
}
