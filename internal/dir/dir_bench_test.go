package dir

import (
	"fmt"
	"sync/atomic"
	"testing"
)

// 基准覆盖题目验收场景，可用（用 -benchtime 限定迭代规模，避免建表堆积）：
//
//	go test ./internal/dir/ -bench=. -benchmem -benchtime=200000x -count=1
//	go test -race ./internal/dir/ -bench=BenchmarkHotDirectoryContendedCreate \
//	    -benchtime=50000x
//
// 重点看 BenchmarkHotDirectoryContendedCreate：多协程抢同一目录锁做
// 建-删，其延迟分布由 TestSLA_HotDirectoryContentionP99Under20ms
// 按 p99 ≤ 20ms 硬性断言。

func BenchmarkLookupHit(b *testing.B) {
	d := New()
	mustLink(b, d, "/b", 1)
	for i := 0; i < 1024; i++ {
		mustLink(b, d, fmt.Sprintf("/b/seed%d", i), i+10)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := d.Lookup(fmt.Sprintf("/b/seed%d", i%1024)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLookupMiss(b *testing.B) {
	d := New()
	mustLink(b, d, "/b", 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := d.Lookup(fmt.Sprintf("/b/miss-%d", i%4096)); err == nil {
			b.Fatal("期望未命中")
		}
	}
}

// BenchmarkCreateUnlinkPair 顺序测量“独占创建 + 删除”一对目录操作，
// 每轮用唯一名并立即删除，目录规模不随 b.N 增长。
func BenchmarkCreateUnlinkPair(b *testing.B) {
	d := New()
	mustLink(b, d, "/b", 1)
	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		path := fmt.Sprintf("/b/p%d", seq.Add(1))
		if err := d.Create(path, int(seq.Add(1))); err != nil {
			b.Fatal(err)
		}
		if err := d.Unlink(path); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHotDirectoryContendedCreate 模拟事故的竞争结构：所有协程在
// 同一个热目录里创建唯一名并立即删除，写操作串行在同一把目录锁上。
func BenchmarkHotDirectoryContendedCreate(b *testing.B) {
	d := New()
	if err := d.Link("/hot", 1); err != nil {
		b.Fatal(err)
	}
	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		worker := int(seq.Add(1)) // 每个 worker 一个稳定编号，避免名字互撞
		i := 0
		for pb.Next() {
			path := fmt.Sprintf("/hot/w%d_%d", worker, i)
			i++
			if err := d.Create(path, int(seq.Add(1))); err != nil {
				b.Fatal(err)
			}
			if err := d.Unlink(path); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkEntriesListing(b *testing.B) {
	d := New()
	mustLink(b, d, "/b", 1)
	for i := 0; i < 1024; i++ {
		mustLink(b, d, fmt.Sprintf("/b/e%d", i), i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		es, err := d.Entries("/b")
		if err != nil || len(es) != 1024 {
			b.Fatalf("listing 异常：%d %v", len(es), err)
		}
	}
}

func BenchmarkFilesCreateAndRead(b *testing.B) {
	fs := NewFiles()
	if err := fs.Table().Link("/data", 1); err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(i)
	}
	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		path := fmt.Sprintf("/data/f%d", seq.Add(1))
		ino, err := fs.CreateFile(path, payload)
		if err != nil {
			b.Fatal(err)
		}
		got, _, err := fs.ReadFile(path)
		if err != nil || len(got) != len(payload) {
			b.Fatalf("读回异常 ino=%d err=%v", ino, err)
		}
		if err := fs.UnlinkFile(path); err != nil {
			b.Fatal(err)
		}
	}
}
