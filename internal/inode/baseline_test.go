//go:build !race

package inode

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// naiveTable 是事故中“无锁、先扫描后置位、裸计数自增”的旧分配器的
// 最小复现模型。它只用于测试对照，绝不参与生产路径。
type naiveTable struct {
	inUse []bool
	used  int
}

func newNaiveTable(n int) *naiveTable { return &naiveTable{inUse: make([]bool, n)} }

// alloc 复刻旧实现的竞争结构：扫描到空闲槽后先让出调度（放大
// check-then-act 窗口），再置位并自增计数——整个过程没有任何锁。
func (t *naiveTable) alloc() int {
	for i := range t.inUse {
		if !t.inUse[i] {
			runtime.Gosched()
			t.inUse[i] = true
			t.used++
			return i
		}
	}
	return -1
}

// TestIncidentBaseline_NaiveAllocatorDrifts 证明验收场景对旧实现敏感：
// 并发一次性分配时，多个分配者会拿到同一个槽位（重复分配），裸 used
// 计数也会与真实占用漂移——这正是“10000 个文件吃掉 10300 个 inode、
// 删除后 900 个无法回收”的机制根源。修复后的 Table 在同等负载下由
// TestTableConcurrentFillNoDuplicate / TestAcceptance_Headline10000NoLeak
// 保证零重复、零泄漏。
func TestIncidentBaseline_NaiveAllocatorDrifts(t *testing.T) {
	const n, g = 20000, 200
	for trial := 0; trial < 5; trial++ {
		naive := newNaiveTable(n)
		reg := make([]int32, n)
		var dup atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < g; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				id := naive.alloc()
				if id >= 0 {
					if atomic.AddInt32(&reg[id], 1) > 1 {
						dup.Add(1)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		marked := 0
		for _, u := range naive.inUse {
			if u {
				marked++
			}
		}
		drift := naive.used - marked
		t.Logf("trial %d：%d 个并发分配，重复槽位事件=%d，裸 used=%d，实际标记=%d，计数漂移=%d",
			trial+1, g, dup.Load(), naive.used, marked, drift)
		// Gosched 放大窗口后，竞争几乎必然复现；只要任一试验观察到
		// 重复分配或计数漂移，就说明该验收场景能区分旧缺陷与修复。
		if dup.Load() > 0 || drift != 0 {
			t.Log("已复现旧实现的并发分配缺陷（对照成立）")
			return
		}
	}
	t.Fatal("连续 5 轮都未复现旧分配器缺陷，对照测试的竞争窗口可能失效")
}
