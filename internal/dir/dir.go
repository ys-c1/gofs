// Package dir 维护目录项与路径解析。
//
// 事故形态：两个进程同时创建同名文件，旧实现是“裸 map + 先查后写”，
// 检查与插入之间没有原子性，并发下一个名字会留下多个指向不同 inode 的
// 目录项（120 个名字指向不同 inode），读到的内容互相覆盖；所有目录操作
// 共用一张大表、临界区之外还有重复扫描，竞争下 p99 从 4ms 涨到 180ms。
//
// 并发模型：
//   - 目录按“父目录节点”拆分，每个目录节点自带一把 RWMutex，目录项是
//     节点内 name -> *dentry 的映射。不同目录的操作互不阻塞，同一目录内
//     的建/删/改名串行化；“检查同名 + 插入”在同一临界区内一次完成，
//     因此同名并发创建至多一个成功，名字与 inode 始终一对一。
//   - 路径解析沿目录树 hand-over-hand 加读锁，热路径只有 map 查找与
//     计数，不做任何 O(目录项数) 的扫描，p99 稳定在预算内。
//   - Unlink 只摘除叶子名字并同步扣减计数；目录非空返回 model.ErrInUse。
//     维护一个含根在内的路径记录计数，与实际遍历计数可互相核对，
//     并发删除/创建交错时目录项总数与成功操作数严格对账。
package dir

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

// Entry 是目录项的对外快照。
type Entry struct {
	Path   string // 规范绝对路径，例如 /work/name
	Name   string // 目录内基名
	Parent string // 父目录绝对路径；根下条目为 "/"
	Inode  int    // 该名字指向的 inode
}

// Stats 是目录表的运行计数快照，所有计数器均单调递增。
type Stats struct {
	Links         int64 // Link 调用成功次数（含覆盖更新）
	Creates       int64 // Create 独占创建成功次数
	ExistFailures int64 // Create 因同名已存在而失败的次数
	Unlinks       int64 // Unlink 成功次数
	Lookups       int64 // Lookup 命中次数
	LookupMisses  int64 // Lookup 未命中次数
}

// dentry 是某个目录节点内的一个名字。
type dentry struct {
	inode int
	// dir 非 nil 表示该路径本身也是一个可容纳子项的目录节点。
	// 骨架语义下 Link 任意绝对路径（如 Link("/a", 4)）后即可在其下
	// 继续 Link("/a/b", 5)，所以每个被 Link/Create 建立的路径都带一个
	// （初始为空的）目录节点。
	dir *dnode
}

// dnode 是一个目录。entries 与 inode 只允许在持有 mu（读或写）时访问。
type dnode struct {
	mu      sync.RWMutex
	inode   int
	entries map[string]*dentry
}

// Table 是并发安全的目录表。所有方法均可被多个 goroutine 并发调用。
type Table struct {
	root *dnode

	// total 是全部路径记录数（含根 "/"），与旧版扁平 map 的 len 语义一致：
	// 每次成功 Link/Create +1，每次成功 Unlink -1。
	total atomic.Int64

	linkOK     atomic.Int64
	createOK   atomic.Int64
	existFail  atomic.Int64
	unlinkOK   atomic.Int64
	lookupOK   atomic.Int64
	lookupMiss atomic.Int64
}

// New 建目录表，根目录固定为 inode 0。
func New() *Table {
	t := &Table{root: &dnode{inode: 0, entries: make(map[string]*dentry)}}
	t.total.Store(1) // 根 "/"
	return t
}

// Parent 返回父目录。该函数是纯字符串操作，与旧实现保持一致。
func (t *Table) Parent(path string) string {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "/"
	}
	return path[:i]
}

// splitSegments 把已确认以 '/' 开头且不等于 "/" 的路径切成非空段。
// 多余的 '/' 按空段跳过（与路径规范化的常见处理一致）；"."、".." 不做
// 特殊解释——路径规范化属于 internal/path 模块的职责。
func splitSegments(path string) []string {
	raw := strings.Split(path, "/")
	seg := make([]string, 0, len(raw)-1)
	for _, s := range raw[1:] {
		if s != "" {
			seg = append(seg, s)
		}
	}
	return seg
}

// validPath 沿用旧 Link 的入参校验。
func validPath(path string, inode int) bool {
	return strings.HasPrefix(path, "/") && path != "/" && inode >= 0
}

// lockParent 沿树下行到最后一段所在的父目录，返回仍持有写锁的父节点与
// 基名；调用方负责 Unlock。任一中间目录缺失则返回 model.ErrNotFound。
//
// 加锁采用 hand-over-hand：先锁当前节点，再锁子节点，随后释放当前节点，
// 任意时刻的锁序都是“祖先 -> 后代”，不存在反向加锁，因而不会死锁。
func (t *Table) lockParent(seg []string) (*dnode, string, error) {
	node := t.root
	node.mu.Lock()
	for _, s := range seg[:len(seg)-1] {
		e := node.entries[s]
		if e == nil || e.dir == nil {
			node.mu.Unlock()
			return nil, "", model.ErrNotFound
		}
		child := e.dir
		child.mu.Lock()
		node.mu.Unlock()
		node = child
	}
	return node, seg[len(seg)-1], nil
}

// lockDirRead 走到 dir 对应的目录节点并以读锁持有返回；调用方负责 RUnlock。
func (t *Table) lockDirRead(dir string) (*dnode, error) {
	if dir == "/" {
		t.root.mu.RLock()
		return t.root, nil
	}
	seg := splitSegments(dir)
	if len(seg) == 0 {
		t.root.mu.RLock()
		return t.root, nil
	}
	node := t.root
	node.mu.RLock()
	for _, s := range seg {
		e := node.entries[s]
		if e == nil || e.dir == nil {
			node.mu.RUnlock()
			return nil, model.ErrNotFound
		}
		child := e.dir
		child.mu.RLock()
		node.mu.RUnlock()
		node = child
	}
	return node, nil
}

// Link 增加（或覆盖）一个目录项，父目录必须已存在。
//
// 保留骨架语义：路径不存在时插入；路径已存在时把它的 inode 更新为新值
// （旧扁平 map 的直接赋值语义），其下已经建立的子目录节点保持不变。
// 并发安全由父目录节点锁保证：同一父目录下的 Link 与 Create/Unlink
// 不会产生 map 并发访问。需要“同名不得重复创建”的独占语义请用 Create。
func (t *Table) Link(path string, inode int) error {
	if !validPath(path, inode) {
		return model.ErrBadOption
	}
	seg := splitSegments(path)
	if len(seg) == 0 {
		return model.ErrBadOption
	}
	parent, name, err := t.lockParent(seg)
	if err != nil {
		return err
	}
	defer parent.mu.Unlock()

	e := parent.entries[name]
	if e == nil {
		parent.entries[name] = &dentry{
			inode: inode,
			dir:   &dnode{inode: inode, entries: make(map[string]*dentry)},
		}
		t.total.Add(1)
	} else {
		// 覆盖 inode；目录节点与其子项保留。
		e.inode = inode
		if e.dir != nil {
			e.dir.inode = inode
		}
	}
	t.linkOK.Add(1)
	return nil
}

// Create 以独占方式创建目录项：名字已存在时返回 model.ErrExist 且不做任何
// 修改。检查同名与插入在父目录同一把锁的临界区内完成，因此 120 个进程
// 同时创建同名文件时恰有一个成功，冲突目录项数恒为 0。
//
// 父目录必须存在，否则返回 model.ErrNotFound；参数非法返回
// model.ErrBadOption。
func (t *Table) Create(path string, inode int) error {
	if !validPath(path, inode) {
		return model.ErrBadOption
	}
	seg := splitSegments(path)
	if len(seg) == 0 {
		return model.ErrBadOption
	}
	parent, name, err := t.lockParent(seg)
	if err != nil {
		return err
	}
	defer parent.mu.Unlock()

	if _, ok := parent.entries[name]; ok {
		t.existFail.Add(1)
		return model.ErrExist
	}
	parent.entries[name] = &dentry{
		inode: inode,
		dir:   &dnode{inode: inode, entries: make(map[string]*dentry)},
	}
	t.total.Add(1)
	t.createOK.Add(1)
	return nil
}

// Unlink 删除一个叶子名字。名字不存在返回 model.ErrNotFound；目标是仍含
// 子项的目录时返回 model.ErrInUse（与 inode 引用语义一致）。删除成功后
// 路径记录计数同步减一，可与成功的 Create/Link 操作数对账。
func (t *Table) Unlink(path string) error {
	if path == "/" || !strings.HasPrefix(path, "/") {
		return model.ErrBadOption
	}
	seg := splitSegments(path)
	if len(seg) == 0 {
		return model.ErrBadOption
	}
	parent, name, err := t.lockParent(seg)
	if err != nil {
		return err
	}
	defer parent.mu.Unlock()

	e := parent.entries[name]
	if e == nil {
		return model.ErrNotFound
	}
	if e.dir != nil {
		e.dir.mu.RLock()
		n := len(e.dir.entries)
		e.dir.mu.RUnlock()
		if n > 0 {
			return model.ErrInUse
		}
	}
	delete(parent.entries, name)
	t.total.Add(-1)
	t.unlinkOK.Add(1)
	return nil
}

// Lookup 解析路径，返回名字指向的 inode；不存在返回 model.ErrNotFound。
// 纯读操作沿树加读锁，可与其他目录的写操作、同目录的其他读操作并发。
func (t *Table) Lookup(path string) (int, error) {
	if path == "/" {
		return 0, nil // 根目录固定 inode 0
	}
	seg := splitSegments(path)
	if len(seg) == 0 {
		t.lookupMiss.Add(1)
		return 0, model.ErrNotFound
	}

	node := t.root
	node.mu.RLock()
	for i, s := range seg {
		e := node.entries[s]
		if e == nil {
			node.mu.RUnlock()
			t.lookupMiss.Add(1)
			return 0, model.ErrNotFound
		}
		if i == len(seg)-1 {
			ino := e.inode
			node.mu.RUnlock()
			t.lookupOK.Add(1)
			return ino, nil
		}
		child := e.dir
		child.mu.RLock()
		node.mu.RUnlock()
		node = child
	}
	t.lookupMiss.Add(1)
	return 0, model.ErrNotFound
}

// Len 返回当前路径记录总数（含根 "/"），与旧版 Table.Len 的口径一致。
// 它是维护中的原子计数，O(1)。
func (t *Table) Len() int { return int(t.total.Load()) }

// CountTree 遍历整棵目录树，返回实际存在的目录项数（不含根）。
// 与 Len()-1 在静止点必须相等；用于发现计数与真实树不一致的孤儿/幻影项。
func (t *Table) CountTree() int { return treeCount(t.root) }

// treeCount 递归统计各目录节点 entries 中的目录项总数。
func treeCount(n *dnode) int {
	n.mu.RLock()
	total := len(n.entries)
	kids := make([]*dnode, 0, total)
	for _, e := range n.entries {
		if e.dir != nil {
			kids = append(kids, e.dir)
		}
	}
	n.mu.RUnlock()
	for _, k := range kids {
		total += treeCount(k)
	}
	return total
}

// Entries 返回某目录的直接子项快照，按 Name 排序。dir 必须是已存在的
// 目录路径（根用 "/"）；目录不存在返回 model.ErrNotFound。
func (t *Table) Entries(dir string) ([]Entry, error) {
	node, err := t.lockDirRead(dir)
	if err != nil {
		return nil, err
	}
	defer node.mu.RUnlock()

	parent := dir
	if parent != "/" {
		parent = strings.TrimSuffix(dir, "/")
	}
	out := make([]Entry, 0, len(node.entries))
	for name, e := range node.entries {
		path := name
		if dir == "/" {
			path = "/" + name
		} else {
			path = strings.TrimSuffix(dir, "/") + "/" + name
		}
		out = append(out, Entry{Path: path, Name: name, Parent: parent, Inode: e.inode})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Snapshot 返回全表所有目录项的一致性快照，按 Path 排序，便于审计与
// 对接 internal/dirfault 的冲突检测。遍历采用“复制节点名表后释放锁再
// 下行”的方式，不会长时间持锁；应在操作静止点做严格对账。
func (t *Table) Snapshot() []Entry {
	var out []Entry
	var collect func(n *dnode, prefix string, parent string)
	collect = func(n *dnode, prefix string, parent string) {
		n.mu.RLock()
		kids := make([]struct {
			name string
			e    *dentry
		}, 0, len(n.entries))
		for name, e := range n.entries {
			kids = append(kids, struct {
				name string
				e    *dentry
			}{name, e})
		}
		n.mu.RUnlock()

		for _, k := range kids {
			path := prefix + k.name
			out = append(out, Entry{Path: path, Name: k.name, Parent: parent, Inode: k.e.inode})
			if k.e.dir != nil {
				collect(k.e.dir, path+"/", path)
			}
		}
	}
	collect(t.root, "/", "/")
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Audit 在操作静止点核对目录表的内部不变量，返回问题描述列表；空列表
// 表示一致。目前核对：维护中的存量计数（含根）必须等于 1 加上树遍历
// 得到的实际目录项数，任何孤儿/幻影项或计数漏减都会在这里暴露。
// 名字在每个目录节点的 map 中键唯一，因此“同名多 inode”在结构上不可能
// 发生；对外部故障注入数据的同名冲突检测请用 internal/dirfault。
//
// 并发进行中调用可能因遍历与计数读取的时间差出现瞬时差异，严格对账应
// 在 WaitGroup 等静止点进行（本包测试均在静止点调用）。
func (t *Table) Audit() []string {
	tree := t.CountTree()
	want := 1 + tree // 根 "/" 计入 total，但不在树的 entries 中
	if got := int(t.total.Load()); got != want {
		return []string{fmt.Sprintf("存量计数 %d 与树遍历目录项 %d 不一致（含根期望 %d）", got, tree, want)}
	}
	return nil
}

// Stats 返回运行计数快照。
func (t *Table) Stats() Stats {
	return Stats{
		Links:         t.linkOK.Load(),
		Creates:       t.createOK.Load(),
		ExistFailures: t.existFail.Load(),
		Unlinks:       t.unlinkOK.Load(),
		Lookups:       t.lookupOK.Load(),
		LookupMisses:  t.lookupMiss.Load(),
	}
}
