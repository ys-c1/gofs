// Package fsck 做元数据一致性扫描与修复。
//
// 本文件提供与存储介质无关的“inode 引用计数 vs 目录项”核对：
//   - Orphans：inode 存在、引用计数为 0 且没有任何目录项指向它；
//   - Dangling：目录项指向一个不存在的 inode；
//   - RefCountMismatch：目录项实际引用数与 inode 记录的引用计数不一致。
//
// 所有结果按 ID/路径排序输出，同一份输入永远得到字节级一致的报告，
// 因此“修复后再扫描”可以直接比较两次报告是否都为空。
package fsck

import (
	"sort"
)

// Report 是检查结果。
type Report struct {
	Orphans          []int
	Dangling         []string
	RefCountMismatch []RefMismatch
}

// RefMismatch 描述一个 inode 的引用计数差异。
type RefMismatch struct {
	Inode    int
	Recorded int // inode 表中记录的引用计数
	Actual   int // 目录项中实际指向它的数量
}

// Empty 报告是否零差异。
func (r Report) Empty() bool {
	return len(r.Orphans) == 0 && len(r.Dangling) == 0 && len(r.RefCountMismatch) == 0
}

// Check 对比 inode 表（inode -> 记录的引用计数）与目录表（路径 -> inode）。
func Check(inodes map[int]int, dirs map[string]int) Report {
	var r Report
	actual := map[int]int{}
	for _, ino := range dirs {
		actual[ino]++
	}
	for ino, refs := range inodes {
		if refs <= 0 && actual[ino] == 0 {
			r.Orphans = append(r.Orphans, ino)
			continue
		}
		if refs != actual[ino] {
			r.RefCountMismatch = append(r.RefCountMismatch, RefMismatch{
				Inode: ino, Recorded: refs, Actual: actual[ino],
			})
		}
	}
	for path, ino := range dirs {
		if _, ok := inodes[ino]; !ok {
			r.Dangling = append(r.Dangling, path)
		}
	}
	sort.Ints(r.Orphans)
	sort.Strings(r.Dangling)
	sort.Slice(r.RefCountMismatch, func(i, j int) bool {
		return r.RefCountMismatch[i].Inode < r.RefCountMismatch[j].Inode
	})
	return r
}

// Clean 按报告清理孤儿 inode，并把引用计数修正为目录表实际值。
// 悬空目录项由 CleanDirs 处理：本函数只操作 inode 表。
// 修复成功返回 nil；修复后再跑 Check 不会出现同样的差异。
func Clean(inodes map[int]int, r Report) (int, error) {
	n := 0
	for _, ino := range r.Orphans {
		if _, ok := inodes[ino]; ok {
			delete(inodes, ino)
			n++
		}
	}
	for _, m := range r.RefCountMismatch {
		if _, ok := inodes[m.Inode]; !ok {
			continue
		}
		if m.Actual <= 0 {
			// 没有任何目录项引用：按孤儿回收。
			delete(inodes, m.Inode)
		} else {
			inodes[m.Inode] = m.Actual
		}
		n++
	}
	return n, nil
}

// CleanDirs 按报告删除悬空目录项（指向不存在 inode 的路径）。
func CleanDirs(dirs map[string]int, r Report) int {
	n := 0
	for _, p := range r.Dangling {
		if _, ok := dirs[p]; ok {
			delete(dirs, p)
			n++
		}
	}
	return n
}
