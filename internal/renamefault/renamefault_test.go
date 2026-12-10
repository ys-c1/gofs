package renamefault

import "testing"

func TestLose(t *testing.T) {
	before := Tree{"/a": 1, "/b": 2}
	after := RenameLose(before, "/a")
	if Lost(before, after) != 1 {
		t.Fatalf("应丢失 1 条：%d", Lost(before, after))
	}
	if _, ok := after["/a"]; ok {
		t.Fatal("源应消失")
	}
	over := SilentOverwrite(Tree{"/a": 1, "/b": 2}, "/a", "/b")
	if over["/b"] != 1 {
		t.Fatalf("应静默覆盖为 1：%v", over)
	}
}
