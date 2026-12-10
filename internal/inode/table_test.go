package inode

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"

	"gofs/internal/model"
)

// TestTableExistingSemantics 锁定骨架原有行为：Alloc/Grab/Drop 引用计数、
// 释放后可复用、表满 ErrNoSpace。
func TestTableExistingSemantics(t *testing.T) {
	tb := NewTable(2)
	a, err := tb.Alloc()
	if err != nil {
		t.Fatal(err)
	}
	if err := tb.Grab(a); err != nil {
		t.Fatal(err)
	}
	if n, _ := tb.Get(a); n.Refs != 2 {
		t.Fatalf("引用应为 2：%d", n.Refs)
	}
	_ = tb.Drop(a)
	_ = tb.Drop(a)
	if _, err := tb.Get(a); err != model.ErrNotFound {
		t.Fatalf("应已释放：%v", err)
	}
	b, _ := tb.Alloc()
	c, _ := tb.Alloc()
	if b == c {
		t.Fatal("同时分配的 inode 不应相同")
	}
	if tb.Used() != 2 {
		t.Fatalf("已用应为 2，实为 %d", tb.Used())
	}
	if tb.Available() != 0 {
		t.Fatalf("可用应为 0，实为 %d", tb.Available())
	}
	if _, err := tb.Alloc(); err != model.ErrNoSpace {
		t.Fatalf("空间不足应报错：%v", err)
	}
	if problems := tb.Audit(); len(problems) != 0 {
		t.Fatalf("Audit 应干净：%v", problems)
	}
}

// TestTableConcurrentAllocReclaim 高并发分配/释放 churn 下：
// 容量充足时不应有分配失败；全部回收后计数与 Audit 完全对账。
// 无重复分配的强证明由 TestTableConcurrentFillNoDuplicate（N 个
// 分配者各取一次，结果必须是 0..n-1 排列）与头条验收提供——churn
// 中同一 id 会被合法复用，不能用跨时间的计数器判重。
func TestTableConcurrentAllocReclaim(t *testing.T) {
	const n = 4096
	tb := NewTable(n)
	var fail, cycles atomic.Int64
	const workers = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 500; i++ {
				id, err := tb.Alloc()
				if err != nil {
					fail.Add(1)
					return
				}
				cycles.Add(1)
				// 模拟文件删除：引用归零回收。
				if err := tb.Drop(id); err != nil {
					t.Errorf("Drop(%d): %v", id, err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if fail.Load() != 0 {
		t.Fatalf("容量充足却出现分配失败 %d", fail.Load())
	}
	if cycles.Load() != workers*500 {
		t.Fatalf("完成循环数异常：%d", cycles.Load())
	}
	if tb.Used() != 0 || tb.Available() != n {
		t.Fatalf("全部回收后 Used=%d Available=%d（期望 0/%d）", tb.Used(), tb.Available(), n)
	}
	if problems := tb.Audit(); len(problems) != 0 {
		t.Fatalf("并发循环后 Audit 不一致：%v", problems)
	}
}

// TestTableConcurrentFillNoDuplicate 一次性并发占满整张表：分配结果必须
// 恰好是 0..n-1 的一个排列，无重复、无失败（n 个分配者各取一个）。
func TestTableConcurrentFillNoDuplicate(t *testing.T) {
	const n = 10000
	tb := NewTable(n)
	ids := make(chan int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id, err := tb.Alloc()
			if err != nil {
				t.Errorf("Alloc: %v", err)
				return
			}
			ids <- id
		}()
	}
	close(start)
	wg.Wait()
	close(ids)
	seen := make(map[int]bool, n)
	for id := range ids {
		if seen[id] {
			t.Fatalf("重复分配 inode %d", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("只拿到 %d 个不同 inode，期望 %d", len(seen), n)
	}
	if tb.Used() != n || tb.Available() != 0 {
		t.Fatalf("占满后 Used=%d Available=%d", tb.Used(), tb.Available())
	}
	if _, err := tb.Alloc(); err != model.ErrNoSpace {
		t.Fatalf("满表应 ErrNoSpace：%v", err)
	}
}

// TestTableStateCodecRoundTrip 状态帧编码/解码后计数、节点状态一致，
// 且损坏帧被明确拒绝。
func TestTableStateCodecRoundTrip(t *testing.T) {
	tb := NewTable(16)
	a, _ := tb.Alloc() // 实际拿到 15（空闲栈 LIFO）
	b, _ := tb.Alloc() // 14
	_ = tb.Grab(a)     // a 的 Refs=2
	if err := tb.Drop(b); err != nil {
		t.Fatal(err) // b 释放
	}
	frame := tb.EncodeState()
	got, err := DecodeState(frame)
	if err != nil {
		t.Fatal(err)
	}
	if got.Total() != 16 || got.Used() != 1 {
		t.Fatalf("解码后 Total=%d Used=%d（期望 16/1）", got.Total(), got.Used())
	}
	n, err := got.Get(a)
	if err != nil || !n.InUse || n.Refs != 2 {
		t.Fatalf("在用节点状态丢失：%+v %v", n, err)
	}
	if _, err := got.Get(b); err != model.ErrNotFound {
		t.Fatalf("已释放节点不应被重建为在用：%v", err)
	}
	if got.Available() != 15 {
		t.Fatalf("解码后 Available=%d，期望 15", got.Available())
	}
	if problems := got.Audit(); len(problems) != 0 {
		t.Fatalf("解码表 Audit 不干净：%v", problems)
	}

	// CRC 损坏：翻转一个状态字节。
	bad := append([]byte(nil), frame...)
	bad[20] ^= 0xff
	if _, err := DecodeState(bad); err != model.ErrCorrupt {
		t.Fatalf("CRC 损坏应返回 ErrCorrupt，实得 %v", err)
	}
	// 魔数损坏。
	badMagic := append([]byte(nil), frame...)
	copy(badMagic[:8], "XXXXXXXX")
	if _, err := DecodeState(badMagic); err != model.ErrCorrupt {
		t.Fatalf("魔数损坏应 ErrCorrupt，实得 %v", err)
	}
	// 截断。
	if _, err := DecodeState(frame[:len(frame)-3]); err != model.ErrCorrupt {
		t.Fatalf("截断帧应 ErrCorrupt，实得 %v", err)
	}
	// 原始帧不被修改且可重复解码。
	if !bytes.Equal(tb.EncodeState(), frame) {
		t.Fatal("重复编码结果不稳定")
	}
}
