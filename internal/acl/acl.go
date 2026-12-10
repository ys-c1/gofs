// Package acl 做权限检查与继承。
package acl

// Rule 是一条权限规则。
type Rule struct {
	Path  string
	UID   int
	Perm  int // 4 读 2 写 1 执行
	Inherit bool
}

// Check 判断用户在路径上是否具备权限。
func Check(rules []Rule, path string, uid, want int) bool {
	for _, r := range rules {
		if r.Path != path || (r.UID != uid && r.UID != -1) {
			continue
		}
		if r.Perm&want == want {
			return true
		}
	}
	return false
}

// Effective 返回继承链上合并后的权限。
func Effective(rules []Rule, parent, path string, uid int) int {
	perm := 0
	for _, r := range rules {
		if r.UID != uid && r.UID != -1 {
			continue
		}
		if r.Path == parent && r.Inherit && r.Path != path {
			perm |= r.Perm
		}
		if r.Path == path {
			perm |= r.Perm
		}
	}
	return perm
}
