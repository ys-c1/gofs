package reserve

import (
	"testing"

	"gofs/internal/model"
)

func TestReserve(t *testing.T) {
	p, err := New(100, 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Take(85, false); err != model.ErrNoSpace {
		t.Fatal("普通申请不应动用预留")
	}
	if err := p.Take(85, true); err != nil {
		t.Fatalf("紧急申请应通过：%v", err)
	}
	if p.FreeNormal() != 0 || p.FreeCritical() != 15 {
		t.Fatalf("可用空间不对：%d %d", p.FreeNormal(), p.FreeCritical())
	}
	p.Release(85)
	if p.FreeNormal() != 80 {
		t.Fatalf("归还后应 80：%d", p.FreeNormal())
	}
	if _, err := New(10, 20); err != model.ErrBadOption {
		t.Fatal("预留超总量应报错")
	}
}
