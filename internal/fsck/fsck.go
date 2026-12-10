// Package fsck 做一致性扫描。
package fsck

// Report 是检查结果。
type Report struct {
	Orphans     []int
	MissingRefs []int
	Dangling    []string
}

// Check 对比 inode 表与目录表。
func Check(inodes map[int]int, dirs map[string]int) Report {
	var r Report
	referenced := map[int]bool{}
	for _, ino := range dirs {
		referenced[ino] = true
	}
	for ino, refs := range inodes {
		if refs == 0 && !referenced[ino] {
			r.Orphans = append(r.Orphans, ino)
		}
	}
	for path, ino := range dirs {
		if _, ok := inodes[ino]; !ok {
			r.Dangling = append(r.Dangling, path)
		}
	}
	for ino, refs := range inodes {
		if refs > 1 && !referenced[ino] {
			r.MissingRefs = append(r.MissingRefs, ino)
		}
	}
	return r
}

// Clean 清理孤儿 inode，返回清理数。
func Clean(inodes map[int]int, r Report) (int, error) {
	n := 0
	for _, ino := range r.Orphans {
		if _, ok := inodes[ino]; !ok {
			continue
		}
		delete(inodes, ino)
		n++
	}
	return n, nil
}
