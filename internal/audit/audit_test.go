package audit

import "testing"

func TestAppendGaps(t *testing.T) {
	l := &Log{}
	if !l.Append(Op{Inode: 1, Seq: 1}) || !l.Append(Op{Inode: 1, Seq: 2}) {
		t.Fatal("应追加成功")
	}
	if l.Append(Op{Inode: 2, Seq: 2}) {
		t.Fatal("序号不递增应拒绝")
	}
	if !l.Append(Op{Inode: 2, Seq: 5}) {
		t.Fatal("跳跃序号应允许但记断点")
	}
	if l.Gaps() != 1 {
		t.Fatalf("断点应为 1：%d", l.Gaps())
	}
	if l.Count(1) != 2 {
		t.Fatalf("inode 1 计数不对：%d", l.Count(1))
	}
}
