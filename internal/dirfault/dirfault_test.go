package dirfault

import "testing"

func TestDuplicate(t *testing.T) {
	es := []Entry{{Name: "a", Inode: 1}, {Name: "b", Inode: 2}}
	out := Duplicate(es, 0, 9)
	got := Conflicts(out)
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("应发现同名冲突：%v", got)
	}
	if len(Conflicts(es)) != 0 {
		t.Fatal("原数据不应冲突")
	}
	if Lost([]string{"a", "z"}, []string{"a"}) != 1 {
		t.Fatal("应统计缺失 1 个")
	}
}
