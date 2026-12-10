package snapshot

import (
	"testing"

	"gofs/internal/model"
)

func TestCOW(t *testing.T) {
	tb := New()
	_ = tb.Create(1)
	if need, _ := tb.Write(1); need {
		t.Fatal("单引用不应复制")
	}
	_ = tb.Clone(1)
	if need, err := tb.Write(1); err != nil || !need {
		t.Fatalf("多引用应复制：%v %v", need, err)
	}
	if tb.Refs(1) != 1 {
		t.Fatalf("复制后引用应减一：%d", tb.Refs(1))
	}
	if need, _ := tb.Write(1); need {
		t.Fatal("已复制后不应再次复制")
	}
	if err := tb.Clone(9); err != model.ErrNotFound {
		t.Fatal("不存在应报错")
	}
}
