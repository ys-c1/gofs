package acl

import "testing"

func TestCheckAndEffective(t *testing.T) {
	rules := []Rule{
		{Path: "/a", UID: 1, Perm: 2, Inherit: true},
		{Path: "/a/b", UID: 1, Perm: 4},
	}
	if !Check(rules, "/a/b", 1, 4) {
		t.Fatal("应可读")
	}
	if Check(rules, "/a/b", 1, 2) {
		t.Fatal("直接规则没有写权限")
	}
	if got := Effective(rules, "/a", "/a/b", 1); got != 6 {
		t.Fatalf("合并权限应为 6：%d", got)
	}
	if Check(rules, "/a/b", 2, 4) {
		t.Fatal("其他用户不应有权限")
	}
}
