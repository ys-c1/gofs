package fsck

import "testing"

func TestCheckAndClean(t *testing.T) {
	inodes := map[int]int{0: 1, 1: 1, 2: 0, 3: 2}
	dirs := map[string]int{"/": 0, "/a": 1, "/x": 9}
	r := Check(inodes, dirs)
	if len(r.Dangling) != 1 || r.Dangling[0] != "/x" {
		t.Fatalf("悬空项不对：%v", r)
	}
	if len(r.Orphans) != 1 || r.Orphans[0] != 2 {
		t.Fatalf("孤儿不对：%v", r)
	}
	n, _ := Clean(inodes, r)
	if n != 1 || len(inodes) != 3 {
		t.Fatalf("清理不对：%d %d", n, len(inodes))
	}
}
