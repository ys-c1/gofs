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
	if len(r.RefCountMismatch) != 1 {
		t.Fatalf("引用计数不一致应有 1 项：%v", r.RefCountMismatch)
	}
	m := r.RefCountMismatch[0]
	if m.Inode != 3 || m.Recorded != 2 || m.Actual != 0 {
		t.Fatalf("引用计数差异不对：%+v", m)
	}
	n, err := Clean(inodes, r)
	if err != nil {
		t.Fatalf("修复不应返回错误：%v", err)
	}
	// 孤儿 2 被删除；inode 3 记录 refs=2 但实际零引用，按孤儿回收；
	// 悬空项 /x 指向不存在的 9，由文件系统层处理，不在 inode 表内。
	if n != 2 || len(inodes) != 2 {
		t.Fatalf("清理不对：%d %d", n, len(inodes))
	}
	// 悬空项 /x 指向不存在的 9，从目录表删除。
	if n := CleanDirs(dirs, r); n != 1 {
		t.Fatalf("悬空目录项清理不对：%d", n)
	}
	// 修复后再次检查必须零差异，且连续两次结果一致。
	r2 := Check(inodes, dirs)
	r3 := Check(inodes, dirs)
	if !r2.Empty() || !r3.Empty() {
		t.Fatalf("修复后仍有差异：%+v %+v", r2, r3)
	}
}

func TestDeterministicReport(t *testing.T) {
	// 同样的输入，多次检查报告必须完全一致（顺序确定）。
	inodes := map[int]int{5: 0, 2: 0, 8: 3, 1: 1}
	dirs := map[string]int{"/z": 5, "/a": 2, "/m": 8, "/": 1}
	first := Check(inodes, dirs)
	for i := 0; i < 20; i++ {
		got := Check(inodes, dirs)
		if !equalReport(first, got) {
			t.Fatalf("报告不确定：%+v != %+v", first, got)
		}
	}
}

func equalReport(a, b Report) bool {
	if len(a.Orphans) != len(b.Orphans) || len(a.Dangling) != len(b.Dangling) ||
		len(a.RefCountMismatch) != len(b.RefCountMismatch) {
		return false
	}
	for i := range a.Orphans {
		if a.Orphans[i] != b.Orphans[i] {
			return false
		}
	}
	for i := range a.Dangling {
		if a.Dangling[i] != b.Dangling[i] {
			return false
		}
	}
	for i := range a.RefCountMismatch {
		if a.RefCountMismatch[i] != b.RefCountMismatch[i] {
			return false
		}
	}
	return true
}
