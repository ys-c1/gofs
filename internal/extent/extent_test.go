package extent

import (
	"testing"

	"gofs/internal/model"
)

func TestAllocFreeMerge(t *testing.T) {
	a := New(10)
	e1, err := a.Alloc(3)
	if err != nil || e1.Start != 0 || e1.Len != 3 {
		t.Fatalf("首次分配不对：%v %v", e1, err)
	}
	e2, _ := a.Alloc(3)
	if e2.Start != 3 {
		t.Fatalf("第二次应紧接：%v", e2)
	}
	if err := a.Free(e1); err != nil {
		t.Fatal(err)
	}
	if err := a.Free(e2); err != nil {
		t.Fatal(err)
	}
	if n := len(a.FreeExtents()); n != 1 {
		t.Fatalf("应合并成一段：%d", n)
	}
	if _, err := a.Alloc(100); err != model.ErrNoSpace {
		t.Fatalf("超额应报错：%v", err)
	}
}
