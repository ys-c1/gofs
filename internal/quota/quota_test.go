package quota

import (
	"testing"

	"gofs/internal/model"
)

func TestChargeRelease(t *testing.T) {
	m := New()
	_ = m.SetLimit("/a", 100)
	if err := m.Charge("/a", 60); err != nil {
		t.Fatal(err)
	}
	if err := m.Charge("/a", 60); err != model.ErrNoSpace {
		t.Fatalf("超额应报错：%v", err)
	}
	if m.Used("/a") != 60 {
		t.Fatalf("超额不应记账：%d", m.Used("/a"))
	}
	m.Release("/a", 100)
	if m.Used("/a") != 0 {
		t.Fatalf("归还后应为 0：%d", m.Used("/a"))
	}
	_ = m.SetLimit("/b", 0)
	if err := m.Charge("/b", 1<<40); err != nil {
		t.Fatalf("不限量应通过：%v", err)
	}
}
