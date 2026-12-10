package lookup

import (
	"testing"

	"gofs/internal/model"
)

func TestInsertFind(t *testing.T) {
	ix, err := New(8)
	if err != nil {
		t.Fatal(err)
	}
	if err := ix.Insert(Entry{Name: "a", Inode: 3}); err != nil {
		t.Fatal(err)
	}
	if err := ix.Insert(Entry{Name: "a", Inode: 4}); err != model.ErrBadOption {
		t.Fatal("重名应报错")
	}
	if v, err := ix.Find("a"); err != nil || v != 3 {
		t.Fatalf("查找不对：%d %v", v, err)
	}
	if _, err := ix.Find("zz"); err != model.ErrNotFound {
		t.Fatal("不存在应报错")
	}
	if ix.Longest() < 1 {
		t.Fatal("桶长应至少为 1")
	}
	if _, err := New(0); err != model.ErrBadOption {
		t.Fatal("零桶应报错")
	}
}
