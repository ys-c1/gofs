package link

import (
	"testing"

	"gofs/internal/model"
)

func TestLinkUnlink(t *testing.T) {
	tb := New()
	if err := tb.Create(1); err != nil {
		t.Fatal(err)
	}
	_ = tb.Link(1)
	_ = tb.Link(1)
	if tb.Count(1) != 3 {
		t.Fatalf("计数不对：%d", tb.Count(1))
	}
	for i := 0; i < 2; i++ {
		if free, err := tb.Unlink(1); err != nil || free {
			t.Fatalf("不应回收：%v %v", free, err)
		}
	}
	if free, err := tb.Unlink(1); err != nil || !free {
		t.Fatalf("应回收：%v %v", free, err)
	}
	if _, err := tb.Unlink(1); err != model.ErrNotFound {
		t.Fatal("已回收应报错")
	}
}
