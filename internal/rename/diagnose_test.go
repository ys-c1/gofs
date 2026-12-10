package rename

import (
	"fmt"
	"testing"
	"time"
)

// naiveTree 逐字复刻修复前 internal/rename 的数据结构与 isDir 判定：
// 单个 map，每次目录判定都遍历全部条目做前缀比较。它只用于诊断对照，
// 证明题面“跨目录改名 300ms”的根因是 O(条目数) 扫描，而非 map 本身。
type naiveTree struct {
	entries map[string]int
}

func newNaiveTree() *naiveTree {
	return &naiveTree{entries: map[string]int{rootPath: 0}}
}

func (n *naiveTree) create(p string, ino int) { n.entries[p] = ino }

func (n *naiveTree) isDir(p string) bool {
	for k := range n.entries {
		if len(k) > len(p) && k[:len(p)+1] == p+"/" {
			return true
		}
	}
	return false
}

// renameCrossDir 复刻旧 Rename 中与性能相关的路径（省略与本题无关的
// 覆盖/目录分支）：每次调用都会执行一次全表 isDir 扫描。
func (n *naiveTree) renameCrossDir(from, to string) {
	ino := n.entries[from]
	if n.isDir(to) && n.isDir(from) {
		return
	}
	delete(n.entries, from)
	n.entries[to] = ino
}

// TestDiagnoseNaiveScanCost 用同一批条目对比旧扫描实现与索引实现的单次
// 跨目录改名耗时，并记录随树规模的缩放。该测试不设易抖动的倍率断言，
// 真实闸门在 TestAcceptCrossDirCountAndLatency（p99 ≤ 20ms）与
// cmd/renamecheck 的 JSON 报告中。
func TestDiagnoseNaiveScanCost(t *testing.T) {
	for _, n := range []int{10000, 40000} {
		naive := newNaiveTree()
		indexed := New()
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("/scan/src/f%06d", i)
			naive.create(p, i+1)
			if err := indexed.Create(p, i+1); err != nil {
				t.Fatal(err)
			}
		}

		const warm = 16
		const samples = 48
		for i := 0; i < warm; i++ {
			src := fmt.Sprintf("/scan/src/f%06d", i)
			naive.renameCrossDir(src, fmt.Sprintf("/scan/w%02d", i))
			if err := indexed.Rename(src, fmt.Sprintf("/scan/w%02d", i), false); err != nil {
				t.Fatal(err)
			}
		}

		var naiveDS, indexedDS []time.Duration
		for i := warm; i < warm+samples; i++ {
			src := fmt.Sprintf("/scan/src/f%06d", i)
			dst := fmt.Sprintf("/scan/dst/f%06d", i)

			start := time.Now()
			naive.renameCrossDir(src, dst)
			naiveDS = append(naiveDS, time.Since(start))

			start = time.Now()
			if err := indexed.Rename(src, dst, false); err != nil {
				t.Fatal(err)
			}
			indexedDS = append(indexedDS, time.Since(start))
		}

		nm := percentile(naiveDS, 0.5)
		np99 := percentile(naiveDS, 0.99)
		im := percentile(indexedDS, 0.5)
		ip99 := percentile(indexedDS, 0.99)
		t.Logf("规模 N=%d：旧全表扫描 median=%v p99=%v；索引版 median=%v p99=%v；中位加速比=%.1fx",
			n, nm, np99, im, ip99, float64(nm)/float64(im))
		if ip99 > 20*time.Millisecond {
			t.Fatalf("索引版 N=%d p99=%v 超过 20ms", n, ip99)
		}
		if _, ok := naive.entries[fmt.Sprintf("/scan/dst/f%06d", warm)]; !ok {
			t.Fatal("诊断 oracle 改名未生效")
		}
	}
}
