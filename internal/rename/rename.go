// Package rename 做原子改名与跨目录约束。
//
// Tree 用“绝对路径 -> 节点号”的扁平命名空间表示目录树：目录不单独建项，
// 只要存在以 "<dir>/" 开头的路径，<dir> 就是一个目录。旧实现每次判定目录
// 都全表扫描 entries，跨目录改名随条目数线性退化（十万级条目下单次可达
// 数百毫秒）。这里额外维护两组计数索引：
//
//   - childCount[dir]：dir 的直接子条目数（路径只比 dir 多一段）；
//   - descCount[dir] ：dir 下任意深度的后代条目总数。
//
// 目录判定因此是 O(1)，一次改名只做 O(路径段数) 的索引平移。
//
// 所有方法都由同一把 RWMutex 保护；Rename 的“校验 + 提交”在同一把写锁内
// 完成，并发改名时检查与提交之间没有窗口：目标存在边界上要么明确失败且
// 零副作用，要么恰好一个改名者提交。
package rename

import (
	"strings"
	"sync"

	"gofs/internal/model"
)

// rootPath 是根目录的规范路径，根条目固定占用节点号 0。
const rootPath = "/"

// ErrTargetExists 是“目标已存在且未允许覆盖”的包内别名，与仓库既有哨兵
// model.ErrInUse 同一个值：既有测试用 == 断言 model.ErrInUse，这里不另起
// 错误类型，保证 errors.Is 与直接比较都成立。
var ErrTargetExists = model.ErrInUse

// Tree 是目录表。
type Tree struct {
	mu sync.RWMutex

	// entries 是路径到节点号的唯一真源。
	entries map[string]int

	// childCount[dir] = 直接子条目数；descCount[dir] = 全部后代条目数。
	childCount map[string]int
	descCount  map[string]int
}

// New 建树，根为 0。
func New() *Tree {
	return &Tree{
		entries:    map[string]int{rootPath: 0},
		childCount: map[string]int{},
		descCount:  map[string]int{},
	}
}

// parentPath 返回 p 的父目录。"/a" 的父目录是 "/"；"/a/b" 的父目录是 "/a"；
// 根与无斜杠的相对路径返回空串。
func parentPath(p string) string {
	if p == rootPath || p == "" {
		return ""
	}
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	if i == 0 {
		return rootPath
	}
	return p[:i]
}

// indexAddLocked 平移一条路径在两组目录计数中的贡献。调用方必须持有写锁。
// delta 为 +1 表示插入条目，-1 表示删除条目。
func (t *Tree) indexAddLocked(p string, delta int) {
	if p == rootPath {
		// 根本身不是任何目录的子条目，也不计入自己的后代。
		return
	}
	par := parentPath(p)
	if par != "" {
		t.childCount[par] += delta
		if t.childCount[par] == 0 {
			delete(t.childCount, par)
		}
	}
	// 从直接父目录到根的每一级祖先，后代总数都要平移。
	for d := par; d != ""; d = parentPath(d) {
		t.descCount[d] += delta
		if t.descCount[d] == 0 {
			delete(t.descCount, d)
		}
	}
}

// insertLocked 写入一个新条目并更新索引。调用方必须持有写锁且路径不存在。
func (t *Tree) insertLocked(p string, ino int) {
	t.entries[p] = ino
	t.indexAddLocked(p, +1)
}

// removeLocked 删除一个条目并更新索引，返回其节点号。调用方必须持有写锁。
func (t *Tree) removeLocked(p string) int {
	ino := t.entries[p]
	delete(t.entries, p)
	t.indexAddLocked(p, -1)
	return ino
}

// isDirLocked 报告 p 是否为目录：根永远是；否则只要 p 下存在任意后代条目。
// 与旧的前缀全表扫描等价，但为 O(1)。调用方必须持有（读或写）锁。
func (t *Tree) isDirLocked(p string) bool {
	if p == rootPath {
		return true
	}
	return t.descCount[p] > 0
}

// Create 建目录项。
func (t *Tree) Create(path string, ino int) error {
	if path == rootPath || ino < 0 {
		return model.ErrBadOption
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.entries[path]; ok {
		return model.ErrBadOption
	}
	t.insertLocked(path, ino)
	return nil
}

// Rename 改名：目标存在时要求显式覆盖。
//
// 不覆盖（overwrite=false）且目标已存在时，返回 model.ErrInUse 且不修改
// 任何状态——源、目标的节点号与全部目录计数保持不变，因此被拒次数再多
// 也不会静默丢弃任何原文件。
//
// 普通改名（目标不存在）把源条目移动到目标路径：命名空间条目总数与各目录
// 项计数保持一致（仅源父目录减一、目标父目录加一）。overwrite=true 且
// 目标已存在时，目标映射被源节点号替换、源路径消失，符合 rename(2) 的
// 覆盖语义；此时两个名字合一，总条目数按语义减少一。
func (t *Tree) Rename(from, to string, overwrite bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	ino, ok := t.entries[from]
	if !ok {
		return model.ErrNotFound
	}
	if from == to {
		return nil
	}
	if _, exists := t.entries[to]; exists && !overwrite {
		// 边界判定先于一切写操作：拒绝即零副作用。
		return model.ErrInUse
	}
	// 保留骨架既有的目录保护：源与目标都是含后代的目录时，扁平条目模型
	// 无法表达整棵子树移动，明确失败而不是留下前缀孤儿。
	if t.isDirLocked(to) && t.isDirLocked(from) {
		return model.ErrInUse
	}

	// 校验全部通过后才提交。先摘源（索引随之平移），再处理目标：
	// 目标已存在且允许覆盖时只替换节点号，路径计数不变；
	// 目标不存在时插入新路径，计数平移到目标父目录。
	t.removeLocked(from)
	if _, exists := t.entries[to]; exists {
		t.entries[to] = ino
	} else {
		t.insertLocked(to, ino)
	}
	return nil
}

// Lookup 查节点号。
func (t *Tree) Lookup(p string) (int, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	ino, ok := t.entries[p]
	return ino, ok
}

// Len 返回命名空间中的路径条目数（含根 "/"）。一次成功的普通改名前后
// Len 不变；拒绝的改名也不变；覆盖已存在目标的改名按两个名字合一减少一。
func (t *Tree) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.entries)
}

// DirEntryCount 返回目录 dir 的直接子条目数（对应目录项数，不含 "."/".."）。
// 例如 Create("/a/x", 1)、Create("/a/y", 2) 后 DirEntryCount("/a") == 2。
func (t *Tree) DirEntryCount(dir string) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.childCount[dir]
}

// DescendantCount 返回目录 dir 下任意深度的条目总数。
func (t *Tree) DescendantCount(dir string) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.descCount[dir]
}

// Snapshot 返回当前 路径 -> 节点号 的副本，供对账与验收比较使用。
func (t *Tree) Snapshot() map[string]int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]int, len(t.entries))
	for k, v := range t.entries {
		out[k] = v
	}
	return out
}
