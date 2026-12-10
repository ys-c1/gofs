// Package linkfault 注入链接计数与实际链接不一致。
package linkfault

// Node 是链接计数记录。
type Node struct {
	Inode int
	Refs  int
	Names []string
}

// Drift 返回计数与名字数之差。
func Drift(n Node) int { return n.Refs - len(n.Names) }

// Dangling 返回计数为正但没有任何名字的节点。
func Dangling(ns []Node) []int {
	var out []int
	for _, n := range ns {
		if n.Refs > 0 && len(n.Names) == 0 {
			out = append(out, n.Inode)
		}
	}
	return out
}
