package writeback

import "testing"

func TestBatchClear(t *testing.T) {
	pages := []Page{{ID: 1, Dirty: true}, {ID: 2}, {ID: 3, Dirty: true}}
	ids := Batch(pages, 1)
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("批量不对：%v", ids)
	}
	if DirtyCount(pages) != 2 {
		t.Fatalf("脏页数不对：%d", DirtyCount(pages))
	}
	if n := Clear(pages, []int{1}); n != 1 {
		t.Fatalf("清理数不对：%d", n)
	}
	if DirtyCount(pages) != 1 {
		t.Fatalf("清理后应为 1：%d", DirtyCount(pages))
	}
}
