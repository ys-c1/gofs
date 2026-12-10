package extentmap

import (
	"testing"

	"gofs/internal/model"
)

func TestSetGetHoles(t *testing.T) {
	x := New()
	if err := x.Set(0, 100); err != nil {
		t.Fatal(err)
	}
	_ = x.Set(2, 102)
	if p, ok := x.Get(0); !ok || p != 100 {
		t.Fatalf("映射不对：%d %v", p, ok)
	}
	if n := x.Holes(0, 4); n != 2 {
		t.Fatalf("空洞应为 2：%d", n)
	}
	if err := x.Set(1, -2); err != model.ErrBadOption {
		t.Fatal("非法物理块应报错")
	}
	if err := x.Set(0, -1); err != nil {
		t.Fatal(err)
	}
	if _, ok := x.Get(0); ok {
		t.Fatal("置空洞后不应有映射")
	}
}
