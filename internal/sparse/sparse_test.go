package sparse

import "testing"

func TestUsedAndSparsity(t *testing.T) {
	es := []Extent{{Start: 300, Len: 100}, {Start: 0, Len: 100}, {Start: 50, Len: 100}}
	if got := Used(es); got != 250 {
		t.Fatalf("占用应为 200：%d", got)
	}
	if Used(nil) != 0 {
		t.Fatal("空集合应为 0")
	}
	if s := Sparsity(1000, 200); s != 0.8 {
		t.Fatalf("空洞比例应为 0.8：%v", s)
	}
	if Sparsity(0, 10) != 0 {
		t.Fatal("零大小应为 0")
	}
}
