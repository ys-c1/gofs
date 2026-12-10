// Package renamefault 注入改名丢失与覆盖成功。
package renamefault

// Tree 是目录项集合。
type Tree map[string]int

// RenameLose 模拟改名后源消失、目标也未建立。
func RenameLose(t Tree, from string) Tree {
	out := Tree{}
	for k, v := range t {
		if k == from {
			continue
		}
		out[k] = v
	}
	return out
}

// SilentOverwrite 模拟目标已存在时静默覆盖。
func SilentOverwrite(t Tree, from, to string) Tree {
	out := Tree{}
	for k, v := range t {
		out[k] = v
	}
	if ino, ok := out[from]; ok {
		out[to] = ino
		delete(out, from)
	}
	return out
}

// Lost 返回源原有但结果中缺失的条目数。
func Lost(before, after Tree) int {
	n := 0
	for k := range before {
		if _, ok := after[k]; !ok {
			n++
		}
	}
	return n
}
