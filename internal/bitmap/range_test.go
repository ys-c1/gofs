package bitmap

import "testing"

func TestRangeSetClearBulkAccounting(t *testing.T) {
	b := New(200)
	// 跨字区间：[10, 140)，覆盖 3 个部分字与 1 个整字。
	changed, err := b.SetRange(10, 130)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 130 || b.Used() != 130 {
		t.Fatalf("批量置位计数不对：changed=%d used=%d", changed, b.Used())
	}
	for i := 10; i < 140; i++ {
		if !b.Get(i) {
			t.Fatalf("位 %d 应置位", i)
		}
	}
	for _, i := range []int{0, 9, 140, 199} {
		if b.Get(i) {
			t.Fatalf("区间外位 %d 不应置位", i)
		}
	}
	// 重复置位返回 0，used 不变。
	if changed, _ := b.SetRange(10, 130); changed != 0 || b.Used() != 130 {
		t.Fatalf("重复置位不应改计数：changed=%d used=%d", changed, b.Used())
	}
	// 批量清空：实际清掉 130 位。
	freed, err := b.ClearRange(10, 130)
	if err != nil {
		t.Fatal(err)
	}
	if freed != 130 || b.Used() != 0 {
		t.Fatalf("批量清空计数不对：freed=%d used=%d", freed, b.Used())
	}
	for i := 10; i < 140; i++ {
		if b.Get(i) {
			t.Fatalf("位 %d 应已清", i)
		}
	}
}

func TestRangeClearPartialAndFullWords(t *testing.T) {
	b := New(128)
	if _, err := b.SetRange(0, 128); err != nil {
		t.Fatal(err)
	}
	// 清掉第一个整字 [0,64) 与第二个字的前 10 位 [64,74)。
	freed, err := b.ClearRange(0, 74)
	if err != nil || freed != 74 || b.Used() != 54 {
		t.Fatalf("跨字清空计数不对：freed=%d used=%d err=%v", freed, b.Used(), err)
	}
	for i := 0; i < 74; i++ {
		if b.Get(i) {
			t.Fatalf("位 %d 应清", i)
		}
	}
	for i := 74; i < 128; i++ {
		if !b.Get(i) {
			t.Fatalf("位 %d 应保留", i)
		}
	}
}

func TestRangeBadArgs(t *testing.T) {
	b := New(16)
	if _, err := b.SetRange(-1, 4); err == nil {
		t.Fatal("负起点应报错")
	}
	if _, err := b.SetRange(10, 10); err == nil {
		t.Fatal("越界应报错")
	}
	if _, err := b.ClearRange(0, 0); err == nil {
		t.Fatal("长度 0 应报错")
	}
	if b.Size() != 16 {
		t.Fatalf("Size 不对：%d", b.Size())
	}
}
