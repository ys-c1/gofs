// Package dirfault 注入目录项重复与丢失。
package dirfault

// Entry 是目录项。
type Entry struct {
	Name  string
	Inode int
}

// Duplicate 复制第 idx 项并换节点号，模拟同名指向不同节点。
func Duplicate(es []Entry, idx, newInode int) []Entry {
	out := append([]Entry(nil), es...)
	if idx < 0 || idx >= len(out) {
		return out
	}
	out = append(out, Entry{Name: es[idx].Name, Inode: newInode})
	return out
}

// Conflicts 返回同名但节点号不同的名字。
func Conflicts(es []Entry) []string {
	seen := map[string]int{}
	var out []string
	marked := map[string]bool{}
	for _, e := range es {
		if ino, ok := seen[e.Name]; ok && ino != e.Inode && !marked[e.Name] {
			out = append(out, e.Name)
			marked[e.Name] = true
			continue
		}
		seen[e.Name] = e.Inode
	}
	return out
}

// Lost 返回期望存在但实际缺失的名字数。
func Lost(expected, actual []string) int {
	got := map[string]bool{}
	for _, a := range actual {
		got[a] = true
	}
	n := 0
	for _, e := range expected {
		if !got[e] {
			n++
		}
	}
	return n
}
