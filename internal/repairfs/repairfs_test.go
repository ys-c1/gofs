package repairfs

import (
	"testing"

	"gofs/internal/model"
)

func TestFixRollback(t *testing.T) {
	cs := []Change{{Inode: 1, Before: 10, After: 20}, {Inode: 2, Before: 5, After: 7}}
	undo, err := Fix(cs)
	if err != nil {
		t.Fatal(err)
	}
	if len(undo) != 2 || undo[0].Before != 20 || undo[0].After != 10 {
		t.Fatalf("回滚信息不对：%v", undo)
	}
	rb := Rollback(undo)
	if rb[0].Inode != 2 || rb[1].Inode != 1 {
		t.Fatalf("应逆序回滚：%v", rb)
	}
	if _, err := Fix(nil); err != model.ErrBadOption {
		t.Fatal("空修改应报错")
	}
}
