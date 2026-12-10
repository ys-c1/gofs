package linkfault

import "testing"

func TestDrift(t *testing.T) {
	n := Node{Inode: 1, Refs: 3, Names: []string{"a", "b"}}
	if Drift(n) != 1 {
		t.Fatalf("偏差应为 1：%d", Drift(n))
	}
	ds := Dangling([]Node{n, {Inode: 2, Refs: 1}})
	if len(ds) != 1 || ds[0] != 2 {
		t.Fatalf("悬空节点不对：%v", ds)
	}
}
