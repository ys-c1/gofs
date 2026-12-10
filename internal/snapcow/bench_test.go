package snapcow

import (
	"sync"
	"testing"
)

func BenchmarkWriteSolo(b *testing.B) {
	const logical = 256
	st := NewStore(logical, logical*8, 64)
	for i := 0; i < logical; i++ {
		_ = st.Write(i, blockData(byte(i), 64))
	}
	st.Snapshot()
	data := blockData(9, 64)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = st.Write(i%logical, data)
	}
}

func BenchmarkWriteConcurrentRead(b *testing.B) {
	const logical = 256
	st := NewStore(logical, logical*8, 64)
	for i := 0; i < logical; i++ {
		_ = st.Write(i, blockData(byte(i), 64))
	}
	snap := st.Snapshot()
	data := blockData(9, 64)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = st.SnapshotRead(snap, 0)
			}
		}
	}()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = st.Write(i%logical, data)
	}
	close(stop)
	wg.Wait()
}

func BenchmarkReadSolo(b *testing.B) {
	const logical = 256
	st := NewStore(logical, logical*2, 64)
	for i := 0; i < logical; i++ {
		_ = st.Write(i, blockData(byte(i), 64))
	}
	snap := st.Snapshot()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = st.SnapshotRead(snap, i%logical)
	}
}

// BenchmarkReadConcurrentWrite 度量快照读在持续写者下的劣化，
// 与 BenchmarkReadSolo 对照，预期差异远小于 20%。
func BenchmarkReadConcurrentWrite(b *testing.B) {
	const logical = 256
	st := NewStore(logical, logical*8, 64)
	for i := 0; i < logical; i++ {
		_ = st.Write(i, blockData(byte(i), 64))
	}
	snap := st.Snapshot()
	data := blockData(9, 64)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		j := 0
		for {
			select {
			case <-stop:
				return
			default:
				_ = st.Write(j%logical, data)
				j++
			}
		}
	}()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = st.SnapshotRead(snap, i%logical)
	}
	close(stop)
	wg.Wait()
}
