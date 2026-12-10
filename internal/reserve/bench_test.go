package reserve

import (
	"fmt"
	"sync/atomic"
	"testing"
)

// BenchmarkPoolTakeRelease 度量 Pool 单次申请+归还的锁与记账开销。
func BenchmarkPoolTakeRelease(b *testing.B) {
	p, err := New(1<<30, 1<<29) // 1GiB 总量 / 512MiB 预留
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := p.Take(4096, false); err != nil {
			b.Fatal(err)
		}
		p.Release(4096)
	}
}

// BenchmarkManagerWriteOverwrite 度量同键覆写热路径（净增量为 0）。
func BenchmarkManagerWriteOverwrite(b *testing.B) {
	m, err := NewManager(1<<30, 1<<29)
	if err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 64)
	for i := range payload {
		payload[i] = byte(i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := m.Write("hot", payload, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkManagerWriteUnique 度量唯一键写入（含 map 增长与载荷拷贝）。
func BenchmarkManagerWriteUnique(b *testing.B) {
	m, err := NewManager(1<<40, 1<<39) // 1TiB / 512GiB，避免容量拒绝
	if err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 32)
	var seq atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("k-%d", seq.Add(1))
		if err := m.Write(key, payload, false); err != nil {
			b.Fatal(err)
		}
	}
}
