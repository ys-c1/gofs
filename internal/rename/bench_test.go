package rename

import (
	"fmt"
	"testing"
)

// BenchmarkRenameRejectExists 是题面“目标存在 + 不覆盖”边界的热路径：
// 每次都应在锁内完成判定并返回 model.ErrInUse，不产生任何写操作。
func BenchmarkRenameRejectExists(b *testing.B) {
	tr := New()
	if err := tr.Create("/bm/src", 1); err != nil {
		b.Fatal(err)
	}
	if err := tr.Create("/bm/dst", 2); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := tr.Rename("/bm/src", "/bm/dst", false); err != ErrTargetExists {
			b.Fatalf("unexpected err: %v", err)
		}
	}
}

// BenchmarkRenamePingPong 测量索引版跨/同目录改名的稳态成本：
// 偶数次覆盖已存在目标，奇数次移动到刚腾出的路径。
func BenchmarkRenamePingPong(b *testing.B) {
	tr := New()
	if err := tr.Create("/bm/a", 1); err != nil {
		b.Fatal(err)
	}
	if err := tr.Create("/bm/b", 2); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			if err := tr.Rename("/bm/a", "/bm/b", true); err != nil {
				b.Fatal(err)
			}
		} else {
			if err := tr.Rename("/bm/b", "/bm/a", true); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkRenameCrossDirLargeTree 在 5 万条目树上测量跨目录改名的稳态
// 成本：固定一对跨目录路径来回移动，每次操作都经过目录计数索引平移，
// 成本不随无关条目数增长（对比旧实现的 O(n) 全表扫描）。
func BenchmarkRenameCrossDirLargeTree(b *testing.B) {
	const n = 50000
	tr := New()
	for i := 0; i < n; i++ {
		if err := tr.Create(fmt.Sprintf("/big/other/f%06d", i), i+1); err != nil {
			b.Fatal(err)
		}
	}
	if err := tr.Create("/big/src/p", 1); err != nil {
		b.Fatal(err)
	}
	if err := tr.Create("/big/dst/p", 2); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			if err := tr.Rename("/big/src/p", "/big/dst/p", true); err != nil {
				b.Fatal(err)
			}
		} else {
			if err := tr.Rename("/big/dst/p", "/big/src/p", true); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkLookup 测量并发读路径。
func BenchmarkLookup(b *testing.B) {
	tr := New()
	for i := 0; i < 10000; i++ {
		if err := tr.Create(fmt.Sprintf("/lk/f%06d", i), i); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tr.Lookup(fmt.Sprintf("/lk/f%06d", i%10000))
	}
}
