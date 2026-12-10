package bigdir

import (
	"testing"

	"gofs/internal/lookup"
)

// TestNaiveFixedChainPathology 用仓库既有的 internal/lookup（固定桶数 +
// 多项式弱哈希的拉链索引）复现题面事故基线：50 万结构化名字下出现上千长链，
// 删除一半（真摘链）之后最长链仍是验收线 40 的几十倍；同一负载下 bigdir
// 把最长链压在结构上限以内。这是“先复现、再诊断、后修复”的对照证据。
func TestNaiveFixedChainPathology(t *testing.T) {
	// 420 个固定桶是“建表时定死、不随项数增长”的典型朴素配置；
	// 弱哈希对 item-0000000 这类顺序名字的聚集在下面的实测数字里可见。
	const naiveBuckets = 420
	ix, err := lookup.New(naiveBuckets)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < TargetEntries; i++ {
		if err := ix.Insert(lookup.Entry{Name: EntryName(i), Inode: i}); err != nil {
			t.Fatalf("朴素基线装载 %d：%v", i, err)
		}
	}
	fullMax := ix.Longest()
	for i := 0; i < TargetEntries/2; i++ {
		if err := ix.Delete(EntryName(i)); err != nil {
			t.Fatalf("朴素基线删除 %d：%v", i, err)
		}
	}
	halfMax := ix.Longest()
	t.Logf("事故基线 lookup.Index：固定桶=%d 满载最长链=%d 删除一半后最长链=%d；题面观测 1200 / 验收线 %d",
		naiveBuckets, fullMax, halfMax, MaxChainLimit)

	if fullMax < 1000 {
		t.Fatalf("朴素基线未能复现千级链：满载最长链仅 %d", fullMax)
	}
	if halfMax <= MaxChainLimit*4 {
		t.Fatalf("删除一半后朴素最长链 %d 仍应是 40 上限的数倍以上", halfMax)
	}

	d := New()
	for i := 0; i < TargetEntries; i++ {
		if err := d.Create(EntryName(i), i); err != nil {
			t.Fatalf("bigdir 装载 %d：%v", i, err)
		}
	}
	for i := 0; i < TargetEntries/2; i++ {
		if err := d.Delete(EntryName(i)); err != nil {
			t.Fatalf("bigdir 删除 %d：%v", i, err)
		}
	}
	mc := d.MaxChain()
	t.Logf("修复对照 bigdir：删半后最长链=%d（结构上限 %d）子表=%d 深度=%d",
		mc, d.ChainCap(), d.SubTables(), d.MaxDepth())
	if mc > MaxChainLimit {
		t.Fatalf("bigdir 最长链 %d 超过题面上限 %d", mc, MaxChainLimit)
	}
}

// TestEntryNameFormat 固定文件名格式与宽度，保证压测命名口径稳定。
func TestEntryNameFormat(t *testing.T) {
	cases := map[int]string{
		0:       "item-0000000",
		42:      "item-0000042",
		500000:  "item-0500000",
		999999:  "item-0999999",
		1000000: "item-1000000",
	}
	for in, want := range cases {
		if got := EntryName(in); got != want {
			t.Fatalf("EntryName(%d)=%q want %q", in, got, want)
		}
	}
}
