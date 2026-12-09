package dir

import (
	"testing"

	"gofs/internal/model"
)

func TestLinkLookup(t *testing.T) {
	d := New()
	if err := d.Link("/a/b", 5); err != model.ErrNotFound {
		t.Fatalf("父目录不存在应报错：%v", err)
	}
	if err := d.Link("/a", 4); err != nil {
		t.Fatal(err)
	}
	if err := d.Link("/a/b", 5); err != nil {
		t.Fatal(err)
	}
	if id, err := d.Lookup("/a/b"); err != nil || id != 5 {
		t.Fatalf("解析不对：%d %v", id, err)
	}
	if d.Parent("/a/b") != "/a" {
		t.Fatalf("父目录不对：%s", d.Parent("/a/b"))
	}
}
