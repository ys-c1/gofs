package rename

import (
	"testing"

	"gofs/internal/model"
)

func TestRename(t *testing.T) {
	tr := New()
	_ = tr.Create("/a", 3)
	_ = tr.Create("/b", 4)
	if err := tr.Rename("/a", "/b", false); err != model.ErrInUse {
		t.Fatal("目标存在且不覆盖应报错")
	}
	if err := tr.Rename("/a", "/b", true); err != nil {
		t.Fatal(err)
	}
	if ino, ok := tr.Lookup("/b"); !ok || ino != 3 {
		t.Fatalf("改名后指向不对：%d %v", ino, ok)
	}
	if _, ok := tr.Lookup("/a"); ok {
		t.Fatal("源路径应消失")
	}
	if err := tr.Rename("/zz", "/yy", false); err != model.ErrNotFound {
		t.Fatal("源不存在应报错")
	}
}
