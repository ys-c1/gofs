package defrag

import (
	"math"
	"testing"

	"gofs/internal/model"
)

func TestCoalesceExtents(t *testing.T) {
	got := CoalesceExtents([]Extent{
		{Start: 10, Len: 5},
		{Start: 0, Len: 4},
		{Start: 4, Len: 6}, // 与 [0,4) 相邻、与 [10,15) 相接（4+6=10）
		{Start: 20, Len: 2},
	})
	want := []Extent{{Start: 0, Len: 15}, {Start: 20, Len: 2}}
	if len(got) != len(want) {
		t.Fatalf("合并后区间数=%d， want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个区间=%+v， want %+v（全部=%+v）", i, got[i], want[i], got)
		}
	}
	if CoalesceExtents(nil) != nil {
		t.Fatal("空输入应返回 nil")
	}
}

func TestFreeGapsAndDegree(t *testing.T) {
	// 占用 [0,10)，设备 100：唯一空闲游程 [10,100) 长 90 -> 外部碎片度 0。
	gaps := FreeGaps([]Extent{{Start: 0, Len: 10}}, 100)
	if len(gaps) != 1 || gaps[0] != (Extent{Start: 10, Len: 90}) {
		t.Fatalf("空闲区间错误: %+v", gaps)
	}
	d, _ := FreeSpaceFragmentation([]Extent{{Start: 0, Len: 10}}, 100)
	if d != 0 {
		t.Fatalf("单一空闲游程碎片度应为 0， got %v", d)
	}

	// 构造 10/10/10 长的占用段，把 230 容量切成
	// 10/10/10/100/60 五段空闲：最大 100，总空闲 190 -> 1-100/190≈0.4737。
	occ2 := []Extent{
		{Start: 10, Len: 10},  // 占用 [10,20)
		{Start: 30, Len: 10},  // 占用 [30,40)
		{Start: 50, Len: 10},  // 占用 [50,60)
		{Start: 160, Len: 10}, // 占用 [160,170)
	}
	// 空闲：[0,10)=10, [20,30)=10, [40,50)=10, [60,160)=100, [170,230)=60
	d2, gaps2 := FreeSpaceFragmentation(occ2, 230)
	// 最大 100，总空闲 190 -> 1-100/190 ≈ 0.4737
	if math.Abs(d2-0.4736842105) > 1e-6 {
		t.Fatalf("外部碎片度=%v， want ~0.4737（gaps=%+v）", d2, gaps2)
	}
}

func TestAllocatorAllocFreeCoalesce(t *testing.T) {
	a := NewAllocator(100, []Extent{{Start: 0, Len: 10}}) // 空闲 [10,100)
	e1, err := a.Alloc(20)
	if err != nil || e1 != (Extent{Start: 10, Len: 20}) {
		t.Fatalf("首次分配错误: %+v %v", e1, err)
	}
	e2, err := a.Alloc(70)
	if err != nil || e2 != (Extent{Start: 30, Len: 70}) {
		t.Fatalf("第二次分配应切剩余区间: %+v %v", e2, err)
	}
	if _, err := a.Alloc(1); err != model.ErrNoSpace {
		t.Fatalf("空间耗尽应返回 ErrNoSpace， got %v", err)
	}
	// 归还 [10,20) 与 [30,100)（e2），中间 [20,30) 仍被 e1... 注意 e1 是 [10,30)？
	// e1={10,20} 实际占用 [10,30)? 不：Alloc(20) 得 {10,20}，剩余空闲 {30,70}；
	// e2 Alloc(70) 得 {30,70}。归还两段后应合并为 [10,100)。
	if err := a.Free(Extent{Start: 10, Len: 20}); err != nil {
		t.Fatal(err)
	}
	if err := a.Free(Extent{Start: 30, Len: 70}); err != nil {
		t.Fatal(err)
	}
	gaps := a.FreeExtents()
	if len(gaps) != 1 || gaps[0] != (Extent{Start: 10, Len: 90}) {
		t.Fatalf("归还后应合并成一条 [10,100)， got %+v", gaps)
	}
	if _, err := a.Alloc(0); err != model.ErrBadOption {
		t.Fatalf("非法长度应报错， got %v", err)
	}
	if err := a.Free(Extent{Start: 999, Len: 1}); err != model.ErrBadOption {
		t.Fatalf("越界归还应报错， got %v", err)
	}
}

func TestAllocatorAllocInGap(t *testing.T) {
	a := NewAllocator(100, nil) // 单空隙 [0,100)
	loc, err := a.AllocInGap(0, 10, 20)
	if err != nil || loc != (Extent{Start: 20, Len: 10}) {
		t.Fatalf("间隙内分配错误: %+v %v", loc, err)
	}
	gaps := a.FreeExtents()
	if len(gaps) != 2 || gaps[0] != (Extent{Start: 0, Len: 20}) || gaps[1] != (Extent{Start: 30, Len: 70}) {
		t.Fatalf("应切成左右两段， got %+v", gaps)
	}
	if _, err := a.AllocInGap(0, 5, 100); err != model.ErrNoSpace {
		t.Fatalf("偏移越界应 ErrNoSpace， got %v", err)
	}
}

func TestLayoutDegreeUsesCoalescedRuns(t *testing.T) {
	// 四段相邻区间在物理上是一条游程，Degree 必须按合并后计数。
	l := &Layout{Total: 1000, Occupied: []Extent{
		{Start: 0, Len: 10}, {Start: 10, Len: 10}, {Start: 20, Len: 10},
	}}
	if got := l.Degree(); got != 1.0/30.0 {
		t.Fatalf("相邻区间应合并为 1 条游程， degree=%v", got)
	}
}
