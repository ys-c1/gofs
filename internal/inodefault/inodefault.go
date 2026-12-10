// Package inodefault 注入引用计数漂移。
package inodefault

// Node 是节点记录。
type Node struct {
	ID   int
	Refs int
	Links int
}

// Drift 返回计数与链接数之差。
func Drift(n Node) int { return n.Refs - n.Links }

// Leak 判断是否泄漏：计数大于链接数。
func Leak(n Node) bool { return n.Refs > n.Links }

// Lost 判断是否丢失：计数小于链接数。
func Lost(n Node) bool { return n.Refs < n.Links }

// Repair 以链接数为准修正计数，返回修正量。
func Repair(n *Node) int {
	d := n.Refs - n.Links
	n.Refs = n.Links
	return d
}
