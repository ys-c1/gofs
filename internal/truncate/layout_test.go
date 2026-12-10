package truncate

import (
	"testing"

	"gofs/internal/model"
)

func TestCutLayoutMatchesPlan(t *testing.T) {
	// 与既有 truncate.Plan(10000, 1000, 4096) 同参数：
	// Plan 给出释放块区间 {Start:1, Len:2}；CutLayout 在单区间布局上
	// 必须切出物理/逻辑一致的 Drop。
	cut, err := CutLayout([]Extent{{Logical: 0, Physical: 0, Blocks: 3}}, 10000, 1000, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if cut.KeepBlocks != 1 || cut.TailLen != 1000 || cut.TailBlock != 0 {
		t.Fatalf("切点元信息不对：%+v", cut)
	}
	if len(cut.Keep) != 1 || cut.Keep[0] != (Extent{Logical: 0, Physical: 0, Blocks: 1}) {
		t.Fatalf("保留区间不对：%v", cut.Keep)
	}
	if len(cut.Drop) != 1 || cut.Drop[0] != (Extent{Logical: 1, Physical: 1, Blocks: 2}) {
		t.Fatalf("释放区间应对齐 Plan 的 {1,2}：%v", cut.Drop)
	}
	if Freed([]Range{{Start: cut.Drop[0].Physical, Len: cut.Drop[0].Blocks}}) != 2 {
		t.Fatal("Freed 口径不一致")
	}
}

func TestCutLayoutAligned8GiB(t *testing.T) {
	const bs = 4096
	const oldBlocks = 1 << 21 // 2097152 = 8GiB/4K
	cut, err := CutLayout([]Extent{{Logical: 0, Physical: 0, Blocks: oldBlocks}},
		HeadlineOldBytes, HeadlineNewBytes, bs)
	if err != nil {
		t.Fatal(err)
	}
	if cut.KeepBlocks != 256 || cut.TailLen != 0 || cut.TailBlock != -1 {
		t.Fatalf("对齐截断不应有尾块：%+v", cut)
	}
	if len(cut.Keep) != 1 || cut.Keep[0].Blocks != 256 {
		t.Fatalf("保留应为前 256 块：%v", cut.Keep)
	}
	if len(cut.Drop) != 1 || cut.Drop[0] != (Extent{Logical: 256, Physical: 256, Blocks: oldBlocks - 256}) {
		t.Fatalf("释放区间不对：%v", cut.Drop)
	}
	if cut.Drop[0].Blocks != 2096896 {
		t.Fatalf("应释放 2096896 块，实得 %d", cut.Drop[0].Blocks)
	}
}

func TestCutLayoutFragmentedSplit(t *testing.T) {
	// 三个不连续区间（物理顺序也与逻辑不同），切点落在第二个区间内部。
	es := []Extent{
		{Logical: 0, Physical: 1000, Blocks: 10},
		{Logical: 10, Physical: 2000, Blocks: 10},
		{Logical: 20, Physical: 500, Blocks: 10},
	}
	// newSize 使 keepBlocks=15（newSize ∈ (14*4096, 15*4096]）。
	newSize := int64(15 * 4096)
	cut, err := CutLayout(es, 30*4096, newSize, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if cut.KeepBlocks != 15 || cut.TailLen != 0 {
		t.Fatalf("应为块对齐切点：%+v", cut)
	}
	// 保留：区间0 整块 10；区间1 前缀 5（物理 2000..2004）。
	wantKeep := []Extent{
		{Logical: 0, Physical: 1000, Blocks: 10},
		{Logical: 10, Physical: 2000, Blocks: 5},
	}
	if len(cut.Keep) != 2 || cut.Keep[1] != wantKeep[1] {
		t.Fatalf("保留布局不对：%v", cut.Keep)
	}
	// 释放：区间1 后缀 5（物理 2005..2009）；区间2 整块（物理 500..509）。
	if len(cut.Drop) != 2 {
		t.Fatalf("应有两个释放区间：%v", cut.Drop)
	}
	dropSum := 0
	for _, d := range cut.Drop {
		dropSum += d.Blocks
	}
	if dropSum != 15 { // 总 30 块 - 保留 15
		t.Fatalf("释放块合计应为 15，实得 %d：%v", dropSum, cut.Drop)
	}
	// 物理区间互不重叠且与保留不重叠。
	if _, err := ValidateLayout(append(append([]Extent(nil), cut.Keep...), cut.Drop...), 30*4096, 4096); err != nil {
		t.Fatalf("切分后布局校验失败：%v", err)
	}
}

func TestCutLayoutZeroAndBadArgs(t *testing.T) {
	cut, err := CutLayout([]Extent{{Logical: 0, Physical: 0, Blocks: 4}}, 16384, 0, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if cut.KeepBlocks != 0 || len(cut.Keep) != 0 || len(cut.Drop) != 1 || cut.Drop[0].Blocks != 4 {
		t.Fatalf("截到 0 应释放全部：%+v", cut)
	}
	if _, err := CutLayout(nil, 100, 50, 0); err != model.ErrBadOption {
		t.Fatalf("块大小 0 应报 ErrBadOption，实得 %v", err)
	}
	if _, err := CutLayout(nil, 100, 100, 4096); err != model.ErrBadOption {
		t.Fatal("等长不属于缩小切分，应报错由上层走 noop")
	}
	if _, err := CutLayout(nil, 100, 200, 4096); err != model.ErrBadOption {
		t.Fatal("扩大应报错由上层走扩展路径")
	}
}

func TestValidateLayoutRejectsOverlap(t *testing.T) {
	if _, err := ValidateLayout([]Extent{
		{Logical: 0, Physical: 0, Blocks: 4},
		{Logical: 3, Physical: 10, Blocks: 2}, // 逻辑重叠
	}, 8192, 4096); err != model.ErrBadOption {
		t.Fatalf("逻辑重叠应拒绝：%v", err)
	}
	if _, err := ValidateLayout([]Extent{
		{Logical: 0, Physical: 0, Blocks: 4},
		{Logical: 4, Physical: 3, Blocks: 2}, // 物理重叠
	}, 8192, 4096); err != model.ErrBadOption {
		t.Fatalf("物理重叠应拒绝：%v", err)
	}
	if _, err := ValidateLayout([]Extent{{Logical: 0, Physical: 0, Blocks: 9}}, 8192, 4096); err != model.ErrBadOption {
		t.Fatal("超出 size 块范围应拒绝")
	}
	// 合法的碎片化布局（物理乱序、带间隔）应通过并按逻辑排序。
	got, err := ValidateLayout([]Extent{
		{Logical: 10, Physical: 500, Blocks: 2},
		{Logical: 0, Physical: 100, Blocks: 4},
	}, 12*4096, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Logical != 0 || got[1].Logical != 10 {
		t.Fatalf("应按逻辑排序：%v", got)
	}
}

func TestCoalesceAndFindExtent(t *testing.T) {
	es := []Extent{
		{Logical: 0, Physical: 0, Blocks: 2},
		{Logical: 2, Physical: 2, Blocks: 3},   // 逻辑+物理都相接 → 合并
		{Logical: 5, Physical: 100, Blocks: 1}, // 逻辑相接但物理不接 → 不合并
	}
	got := Coalesce(es)
	if len(got) != 2 || got[0] != (Extent{Logical: 0, Physical: 0, Blocks: 5}) || got[1].Physical != 100 {
		t.Fatalf("合并结果不对：%v", got)
	}
	if e, ok := FindExtent(got, 4); !ok || e != (Extent{Logical: 0, Physical: 0, Blocks: 5}) {
		t.Fatalf("块 4 应落在合并区间 {0,0,5}：%+v %v", e, ok)
	}
	// 合并区间内逻辑块 4 的物理映射 = 区间物理起点 + (4-逻辑起点) = 4。
	if phys := got[0].Physical + (4 - got[0].Logical); phys != 4 {
		t.Fatalf("块 4 的物理映射应为 4，实得 %d", phys)
	}
	if _, ok := FindExtent(got, 6); ok {
		t.Fatal("块 6 是空洞，不应找到映射")
	}
}

func TestPatternByteDeterministicAndVaried(t *testing.T) {
	if PatternByte(12345) != PatternByte(12345) {
		t.Fatal("同一偏移必须得到同一字节")
	}
	seen := map[byte]int{}
	for off := int64(0); off < 4096; off++ {
		seen[PatternByte(off)]++
	}
	if len(seen) < 200 {
		t.Fatalf("块内模式多样性不足：只出现 %d 种字节", len(seen))
	}
}
