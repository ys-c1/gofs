package bitmap

import (
	"testing"

	"gofs/internal/model"
)

func TestSetClearFindRun(t *testing.T) {
	b := New(16)
	_ = b.Set(0)
	_ = b.Set(1)
	start, err := b.FindRun(3)
	if err != nil || start != 2 {
		t.Fatalf("应找到 2 起的三块：%d %v", start, err)
	}
	if b.Used() != 2 {
		t.Fatalf("已用不对：%d", b.Used())
	}
	_ = b.Clear(0)
	if b.Get(0) {
		t.Fatal("清位失败")
	}
	for i := 0; i < 16; i++ {
		_ = b.Set(i)
	}
	if _, err := b.FindRun(2); err != model.ErrNoSpace {
		t.Fatalf("满位应报错：%v", err)
	}
}
