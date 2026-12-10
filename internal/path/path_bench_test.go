package path

import (
	"strings"
	"testing"

	"gofs/internal/model"
)

// 基准覆盖题目给出的全部关键场景，可用：
//
//	go test ./internal/path/ -bench=. -benchmem -count=3
//
// 查看 ns/op 与 B/op；这些数字是验收阈值（环 10ms、普通 1ms）的量级证据。

func BenchmarkNormalizeCanonical(b *testing.B) {
	p := "/usr/local/lib/gofs/modules/path/resolve"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Normalize(p); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNormalizeMessy4K(b *testing.B) {
	p := "/" + strings.Repeat("a/", 500) + "b/./c/../d//" + strings.Repeat("x", 3000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Normalize(p); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNormalizeLong200kSegments(b *testing.B) {
	var sb strings.Builder
	sb.Grow(400000)
	for i := 0; i < 200000; i++ {
		sb.WriteByte('/')
		sb.WriteByte('a')
	}
	p := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Normalize(p); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkResolveThreeHop 题目“3 层符号链接”的正常路径场景。
func BenchmarkResolveThreeHop(b *testing.B) {
	links := map[string]string{
		"/l1": "/l2",
		"/l2": "/l3",
		"/l3": "/real/path/to/target",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := Resolve("/l1", links, 40)
		if err != nil || got != "/real/path/to/target" {
			b.Fatalf("unexpected: %q %v", got, err)
		}
	}
}

// BenchmarkResolveCycleHugeDepth 环状链接 + 超大 maxDepth：
// 耗时必须只取决于环长（2 跳），与深度参数无关。
func BenchmarkResolveCycleHugeDepth(b *testing.B) {
	links := map[string]string{"/a": "/b", "/b": "/a"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Resolve("/a", links, 1<<30); err != model.ErrCorrupt {
			b.Fatalf("want ErrCorrupt, got %v", err)
		}
	}
}
