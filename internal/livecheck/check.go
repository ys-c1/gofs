// Package livecheck 里 Check 的实现。
package livecheck

import (
	"sort"
)

// Report 是一次一致性检查的结果。所有切片按编号/路径排序，保证并发下多次
// 检查的输出可逐项对比。
type Report struct {
	// Leaked 是存储引用计数大于目录项引用数的 inode（引用泄漏）。
	Leaked []int
	// Lost 是存储引用计数小于目录项引用数的 inode（引用丢失）。
	Lost []int
	// Orphans 是在用但没有任何目录项引用的 inode。
	Orphans []int
	// Dangling 是指向不存在或已释放 inode 的目录项路径。
	Dangling []string

	// ScannedInodes 与 ScannedEntries 是本次检查看到的记录数，用于确认
	// 检查覆盖全量而非抽样。
	ScannedInodes  int
	ScannedEntries int
}

// Findings 返回不一致总数。
func (r Report) Findings() int {
	return len(r.Leaked) + len(r.Lost) + len(r.Orphans) + len(r.Dangling)
}

// liveSet 是 inode 在用状态的快照集合。绝大多数 inode 编号稠密，用位图；
// 编号异常大时退化为 map，避免为稀疏编号分配巨量内存。
type liveSet struct {
	bits []uint64
	big  map[int]struct{}
}

const liveSparseThreshold = 1 << 26 // 超过这个编号改用 map

func newLiveSet() *liveSet { return &liveSet{bits: make([]uint64, 1024)} }

func (l *liveSet) mark(id int) {
	if id >= liveSparseThreshold {
		if l.big == nil {
			l.big = map[int]struct{}{}
		}
		l.big[id] = struct{}{}
		return
	}
	w := id >> 6
	if w >= len(l.bits) {
		n := len(l.bits)
		for n <= w {
			n <<= 1
		}
		grown := make([]uint64, n)
		copy(grown, l.bits)
		l.bits = grown
	}
	l.bits[w] |= 1 << uint(id&63)
}

func (l *liveSet) has(id int) bool {
	if id >= liveSparseThreshold {
		_, ok := l.big[id]
		return ok
	}
	w := id >> 6
	if w >= len(l.bits) {
		return false
	}
	return l.bits[w]&(1<<uint(id&63)) != 0
}

// Check 在写入进行中做一次全量一致性检查。
//
// 两遍流式扫描：第一遍只看 inode 记录，Refs 与 DirCount 同记录同事务提交，
// 单条记录内部自洽，因此直接比较即得泄漏/丢失/孤儿；同时顺带记录“在用集合”。
// 第二遍看目录项，用第一遍的在用集合判断是否疑似悬空，命中者才进入候选。
// 候选最后在写互斥锁下复核：复核期间没有提交能穿插，稳定存在才算不一致。
// 健康写入不会产生候选，复核代价接近零，写路径也不会被检查阻塞。
func (s *Store) Check() Report {
	var r Report
	r.Leaked = make([]int, 0, 8)
	r.Lost = make([]int, 0, 8)
	r.Orphans = make([]int, 0, 8)
	r.Dangling = make([]string, 0, 8)

	live := newLiveSet()

	s.scanInodes(func(rec inodeRec) {
		r.ScannedInodes++
		if !rec.InUse {
			return
		}
		live.mark(rec.ID)
		switch {
		case rec.DirCount == 0:
			// 在用却没有任何目录项：孤立 inode。即使引用数非零也不再
			// 重复计入其它类，保证四类结果互不重叠。
			r.Orphans = append(r.Orphans, rec.ID)
		case rec.Refs > rec.DirCount:
			r.Leaked = append(r.Leaked, rec.ID)
		case rec.Refs < rec.DirCount:
			r.Lost = append(r.Lost, rec.ID)
		}
	})

	type suspect struct {
		path string
		ver  uint64
		ino  int
	}
	var suspects []suspect

	s.scanEntries(func(rec entryRec) {
		r.ScannedEntries++
		if live.has(rec.Inode) {
			return
		}
		// 目录项可能和 inode 的创建/释放并发，先记候选。
		suspects = append(suspects, suspect{path: rec.Path, ver: rec.Ver, ino: rec.Inode})
	})

	// 复核候选：分块持写互斥锁，保证每块内状态不被提交改变。
	const chunk = 8192
	for start := 0; start < len(suspects); start += chunk {
		end := start + chunk
		if end > len(suspects) {
			end = len(suspects)
		}
		s.wmu.Lock()
		for _, c := range suspects[start:end] {
			rec, ok := s.entries[pathShard(c.path)].m[c.path]
			if !ok || rec.Ver != c.ver || rec.Inode != c.ino {
				continue // 候选之后被改写或删除，不是稳定不一致
			}
			ino, ok := s.inodes[c.ino&shardMask].m[c.ino]
			if ok && ino.InUse {
				continue // 已被并发创建，不再是悬空
			}
			r.Dangling = append(r.Dangling, c.path)
		}
		s.wmu.Unlock()
	}

	sort.Ints(r.Leaked)
	sort.Ints(r.Lost)
	sort.Ints(r.Orphans)
	sort.Strings(r.Dangling)
	return r
}

// Equal 判断两次报告是否完全一致，用于并发一致性断言。
func (r Report) Equal(o Report) bool {
	return equalInts(r.Leaked, o.Leaked) &&
		equalInts(r.Lost, o.Lost) &&
		equalInts(r.Orphans, o.Orphans) &&
		equalStrings(r.Dangling, o.Dangling)
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
