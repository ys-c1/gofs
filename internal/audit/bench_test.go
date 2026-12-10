package audit

import "testing"

var benchKinds = []string{"create", "rename", "chmod", "unlink", "write", "lookup", "mkdir", "fsync"}

// BenchmarkRecordMemory 度量纯内存路径的单次写入开销（序号分配+索引）。
// 运行：go test -bench=BenchmarkRecordMemory -benchtime=200000x ./internal/audit/
func BenchmarkRecordMemory(b *testing.B) {
	l := New()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := l.Record(i%64+1, benchKinds[i%len(benchKinds)]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRecordFile 度量文件日志路径（CRC 帧 + 单次 write + 索引）。
func BenchmarkRecordFile(b *testing.B) {
	dir := b.TempDir()
	l, err := Open(dir, WithSegmentBytes(64<<20))
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := l.Record(i%64+1, benchKinds[i%len(benchKinds)]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkConcurrentRecordFile 度量 16 个 goroutine 竞争下的写入吞吐。
func BenchmarkConcurrentRecordFile(b *testing.B) {
	dir := b.TempDir()
	l, err := Open(dir, WithSegmentBytes(64<<20))
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, err := l.Record(i%16+1, benchKinds[i%len(benchKinds)]); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}
