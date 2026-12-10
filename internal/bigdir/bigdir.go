// Package bigdir 实现单个超大目录的有界链哈希索引。
//
// 事故模型：固定桶数的拉链哈希（仓库里的 internal/lookup 就是这种形态）在
// 50 万目录项、结构化文件名和弱多项式哈希下会形成上千长度的冲突链，查找耗时
// 随链长线性增长；删除一半之后，旧链节点要么以墓碑形式留在链上、要么重建
// 拓扑时被重新聚集，最长链仍有 1200，查找从 0.4ms 劣化到 32ms。
//
// bigdir 的修法对应四个根因：
//
//   - 强哈希：FNV-1a 64 位字节哈希再加 splitmix64 终混，消除顺序文件名在
//     弱取模哈希下的结构性聚集；种子可配，便于多随机种子验收。
//   - 有界链 + 层级分裂：叶子仍是拉链，但链长达到 SplitAt 就按后续哈希位把
//     该桶分裂成一张子表（哈希树，思路等同 ext4 htree / 可扩展哈希）。任何
//     时刻一次查找线性扫描的叶子链都短于 SplitAt（默认 16，结构上远低于
//     题面最长链 40 的硬上限），而不是靠概率保证。
//   - 删除收缩：Delete 真摘链；子表总项数降到 CollapseAt 以下且没有更深层
//     溢出时合并回父链。50 万项边界上反复创建删除，拓扑和内存都不累积。
//   - 并发一致：一把 RWMutex 把同名 Create 的判重与插入做成原子临界区，
//     读多写少；任意并发交错下 name -> inode 的映射都是线性一致的，不会
//     读到半截链或同一个名字对应两个节点号。
//
// 验收口径（与题面一一对应）见本文件常量与 cmd/bigdirverify。
package bigdir

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"gofs/internal/model"
)

// 题面给出的验收边界。测试与 cmd/bigdirverify 共用，避免口径漂移。
const (
	// TargetEntries 是事故目录的项数边界。
	TargetEntries = 500000
	// MaxChainLimit 是“最长链不超过 40”的硬指标。
	MaxChainLimit = 40
	// LookupBudget 是单次查找耗时上限 2ms。
	LookupBudget = 2 * time.Millisecond
	// MemoryBudget 是目录结构内存上限 128MB。
	MemoryBudget = 128 << 20
	// MaxNameLen 对齐真实文件系统 NAME_MAX，超长名字直接判参数非法。
	MaxNameLen = 255
)

const (
	// DefaultPrimaryBits 根表桶数 = 1<<16 = 65536；50 万项平均链长约 7.6，
	// 低于分裂阈值，常态下就是一张扁平拉链表。
	DefaultPrimaryBits = 16
	// DefaultSplitBits 每次分裂多取 4 个哈希位，子表 16 个桶。
	DefaultSplitBits = 4
	// DefaultSplitAt 叶子链达到 16 即分裂，故稳定态叶子链最长 15。
	DefaultSplitAt = 16
	// DefaultCollapseAt 子表收缩到 8 项以下才合并，与 16 形成迟滞，
	// 避免在阈值附近反复分裂合并。
	DefaultCollapseAt = 8
)

// ErrExists 表示同名目录项已存在。
var ErrExists = errors.New("目录项已存在")

// Options 控制索引拓扑。零值经 Normalize 后取默认值。
type Options struct {
	// PrimaryBits 根表使用的哈希高位数，根桶数为 1<<PrimaryBits。
	PrimaryBits int
	// SplitBits 每次层级分裂使用的哈希位数。
	SplitBits int
	// SplitAt 叶子链长度达到该值即分裂。
	SplitAt int
	// CollapseAt 子表总项数不超过该值且无深层溢出时合并回父链。
	CollapseAt int
	// Seed 哈希种子；0 会回落到内置固定种子。
	Seed uint64
}

// DefaultOptions 返回面向 50 万项目标的默认配置。
func DefaultOptions() Options {
	return Options{
		PrimaryBits: DefaultPrimaryBits,
		SplitBits:   DefaultSplitBits,
		SplitAt:     DefaultSplitAt,
		CollapseAt:  DefaultCollapseAt,
		Seed:        0x9e3779b97f4a7c15,
	}
}

// Normalize 补齐非法/零值配置，保证任何 Options 都能构造出有界结构。
func (o Options) Normalize() Options {
	d := DefaultOptions()
	if o.PrimaryBits < 1 || o.PrimaryBits > 32 {
		o.PrimaryBits = d.PrimaryBits
	}
	if o.SplitBits < 1 || o.SplitBits > 8 {
		o.SplitBits = d.SplitBits
	}
	if o.SplitAt < 2 {
		o.SplitAt = d.SplitAt
	}
	if o.CollapseAt < 1 || o.CollapseAt >= o.SplitAt {
		o.CollapseAt = o.SplitAt / 2
		if o.CollapseAt < 1 {
			o.CollapseAt = 1
		}
	}
	if o.Seed == 0 {
		o.Seed = d.Seed
	}
	return o
}

// node 是拉链上的一个目录项节点，侵入式链表省去切片扩容与额外指针数组。
type node struct {
	name  string
	inode int
	next  *node
}

// bucket 是一个哈希桶：sub 为 nil 时用 head 拉链；
// 链过长被分裂后，head 清空、sub 指向一层子表。
type bucket struct {
	head *node
	n    int
	sub  *table
}

// table 是哈希树的一层。used 表示进入本表之前已经消耗的哈希位数，
// bits 是本表取位宽度，本层桶号取哈希的第 used..used+bits-1 位。
type table struct {
	buckets []bucket
	bits    int
	used    int
	depth   int
	total   int // 本层子树内的存活节点总数
}

// Stats 是可观测的结构与计数快照。
type Stats struct {
	Len            int
	MaxChain       int
	SubTables      int
	MaxDepth       int
	AccountedBytes int64
	Splits         int64
	Collapses      int64
	Creates        int64
	Deletes        int64
	Lookups        int64
}

// Directory 是单个大目录的有界链哈希索引，零值不可用，请用 New 构造。
type Directory struct {
	mu        sync.RWMutex
	opt       Options
	root      table
	nameBytes int64

	splits    atomic.Int64
	collapses atomic.Int64
	creates   atomic.Int64
	deletes   atomic.Int64
	lookups   atomic.Int64
}

// New 用默认配置建目录索引。
func New() *Directory { return NewWithOptions(DefaultOptions()) }

// NewWithOptions 用指定配置建目录索引。
func NewWithOptions(o Options) *Directory {
	o = o.Normalize()
	d := &Directory{opt: o}
	d.root = table{
		buckets: make([]bucket, 1<<o.PrimaryBits),
		bits:    o.PrimaryBits,
	}
	return d
}

// EntryName 生成验收与压测统一使用的定长顺序文件名，
// 模拟事故中 file-0000000 这一类结构化名字。
func EntryName(i int) string {
	return formatEntryName(i)
}

// hashName 是强哈希：FNV-1a 字节迭代后做 splitmix64 终混。
// 不使用 rune 多项式取模，避免顺序名字在小桶数下被数学结构聚集。
func hashName(name string, seed uint64) uint64 {
	h := uint64(1469598103934665603) ^ seed
	for i := 0; i < len(name); i++ {
		h ^= uint64(name[i])
		h *= 1099511628211
	}
	return splitmix64(h)
}

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// slot 返回哈希 h 在本表中的桶下标。
func (t *table) slot(h uint64) int {
	shift := uint(64 - t.used - t.bits)
	return int((h >> shift) & (uint64(1)<<uint(t.bits) - 1))
}

// Create 增加一个目录项。同名返回 ErrExists；参数非法返回 model.ErrBadOption。
// 并发安全：判重与插入在同一把写锁内完成。
func (d *Directory) Create(name string, inode int) error {
	if len(name) == 0 || len(name) > MaxNameLen || inode < 0 {
		return model.ErrBadOption
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	h := hashName(name, d.opt.Seed)
	// 先走到叶子链做同名判重，再统一给路径上每一层表的 total +1。
	// total 是“本层子树存活节点数”，插入与删除都必须沿整条路径记账，
	// 否则父表计数会漏掉分裂后落入子表的节点，收缩判定也会随之失真。
	path := make([]*table, 0, 8)
	t := &d.root
	for {
		path = append(path, t)
		b := &t.buckets[t.slot(h)]
		if b.sub == nil {
			for n := b.head; n != nil; n = n.next {
				if n.name == name {
					return ErrExists
				}
			}
			for _, pt := range path {
				pt.total++
			}
			n := &node{name: name, inode: inode, next: b.head}
			b.head = n
			b.n++
			d.nameBytes += int64(len(name))
			d.creates.Add(1)
			if b.n >= d.opt.SplitAt && d.canSplit(t) {
				d.splitBucket(b, t)
			}
			return nil
		}
		t = b.sub
	}
}

// canSplit 判断再深一层是否还有足够的哈希位可取（64 位哈希的硬边界）。
// 强哈希下实际深度远小于此；这只是防止极端配置下移位越界。
func (d *Directory) canSplit(t *table) bool {
	return t.used+t.bits+d.opt.SplitBits <= 64
}

// Lookup 按名字查节点号。不存在返回 0 与 model.ErrNotFound。
func (d *Directory) Lookup(name string) (int, error) {
	d.lookups.Add(1)
	d.mu.RLock()
	defer d.mu.RUnlock()

	h := hashName(name, d.opt.Seed)
	t := &d.root
	for {
		b := &t.buckets[t.slot(h)]
		if b.sub == nil {
			for n := b.head; n != nil; n = n.next {
				if n.name == name {
					return n.inode, nil
				}
			}
			return 0, model.ErrNotFound
		}
		t = b.sub
	}
}

// Delete 删除目录项并真摘链；不存在返回 model.ErrNotFound。
// 删除后若子表足够稀疏则收缩合并，保证长期 churn 下拓扑不膨胀。
func (d *Directory) Delete(name string) error {
	if len(name) == 0 || len(name) > MaxNameLen {
		return model.ErrBadOption
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	h := hashName(name, d.opt.Seed)
	if !d.remove(&d.root, h, name) {
		return model.ErrNotFound
	}
	d.nameBytes -= int64(len(name))
	d.deletes.Add(1)
	return nil
}

// remove 在表 t 中删除名字，返回是否命中。
func (d *Directory) remove(t *table, h uint64, name string) bool {
	b := &t.buckets[t.slot(h)]
	if b.sub == nil {
		var prev *node
		for n := b.head; n != nil; prev, n = n, n.next {
			if n.name == name {
				if prev == nil {
					b.head = n.next
				} else {
					prev.next = n.next
				}
				b.n--
				t.total--
				return true
			}
		}
		return false
	}
	if d.remove(b.sub, h, name) {
		t.total--
		d.maybeCollapse(b)
		return true
	}
	return false
}

// splitBucket 把过长叶子链 b 按后续哈希位分裂成一层子表。
func (d *Directory) splitBucket(b *bucket, parent *table) {
	st := &table{
		buckets: make([]bucket, 1<<d.opt.SplitBits),
		bits:    d.opt.SplitBits,
		used:    parent.used + parent.bits,
		depth:   parent.depth + 1,
	}
	chain := b.head
	for chain != nil {
		next := chain.next // 先保存原链后继，下面会改写 chain.next
		hh := hashName(chain.name, d.opt.Seed)
		sb := &st.buckets[st.slot(hh)]
		chain.next = sb.head
		sb.head = chain
		sb.n++
		st.total++
		if sb.n >= d.opt.SplitAt && d.canSplit(st) {
			d.splitBucket(sb, st)
		}
		chain = next
	}
	b.head = nil
	b.n = 0
	b.sub = st
	d.splits.Add(1)
}

// maybeCollapse 在子表足够空且没有更深溢出时，把整层子表拍回父桶拉链。
func (d *Directory) maybeCollapse(b *bucket) {
	st := b.sub
	if st == nil || st.total > d.opt.CollapseAt || tableHasNestedSub(st) {
		return
	}
	var head *node
	n := 0
	for i := range st.buckets {
		sb := &st.buckets[i]
		for x := sb.head; x != nil; {
			nx := x.next
			x.next = head
			head = x
			n++
			x = nx
		}
	}
	b.head = head
	b.n = n
	b.sub = nil
	d.collapses.Add(1)
}

func tableHasNestedSub(t *table) bool {
	for i := range t.buckets {
		if t.buckets[i].sub != nil {
			return true
		}
	}
	return false
}

// Len 返回当前目录项数。
func (d *Directory) Len() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.root.total
}

// ChainCap 返回稳定态单个叶子链允许的最大长度（SplitAt-1）。
func (d *Directory) ChainCap() int { return d.opt.SplitAt - 1 }

// MaxChain 返回所有层级中最长的叶子拉链长度。任何时刻它都不超过 ChainCap。
func (d *Directory) MaxChain() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	max := 0
	d.walkTables(&d.root, func(t *table) {
		for i := range t.buckets {
			if t.buckets[i].sub == nil && t.buckets[i].n > max {
				max = t.buckets[i].n
			}
		}
	})
	return max
}

// SubTables 返回除根表外当前存活的子表数量。
func (d *Directory) SubTables() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	n := 0
	d.walkTables(&d.root, func(t *table) {
		if t != &d.root {
			n++
		}
	})
	return n
}

// MaxDepth 返回当前哈希树最大深度（根为 0）。
func (d *Directory) MaxDepth() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	max := 0
	d.walkTables(&d.root, func(t *table) {
		if t.depth > max {
			max = t.depth
		}
	})
	return max
}

// AccountedBytes 是按实际分配结构精确估算的内存占用：
// 节点结构体 + 名字字节 + 每一层表与桶数组。不含 Go 运行时与分配器
// 尺寸类舍入，作为 128MB 预算的结构口径；进程 RSS 由验收程序另测。
func (d *Directory) AccountedBytes() int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var bytes int64 = int64(unsafe.Sizeof(node{}))*int64(d.root.total) + d.nameBytes
	d.walkTables(&d.root, func(t *table) {
		bytes += int64(unsafe.Sizeof(table{})) + int64(unsafe.Sizeof(bucket{}))*int64(len(t.buckets))
	})
	return bytes
}

// Stats 返回结构拓扑与操作计数快照。
func (d *Directory) Stats() Stats {
	d.mu.RLock()
	st := Stats{
		Len:            d.root.total,
		AccountedBytes: d.accountedBytesLocked(),
		Splits:         d.splits.Load(),
		Collapses:      d.collapses.Load(),
		Creates:        d.creates.Load(),
		Deletes:        d.deletes.Load(),
		Lookups:        d.lookups.Load(),
	}
	maxChain, subTables, maxDepth := 0, 0, 0
	d.walkTables(&d.root, func(t *table) {
		if t != &d.root {
			subTables++
		}
		if t.depth > maxDepth {
			maxDepth = t.depth
		}
		for i := range t.buckets {
			b := &t.buckets[i]
			if b.sub == nil && b.n > maxChain {
				maxChain = b.n
			}
		}
	})
	d.mu.RUnlock()
	st.MaxChain = maxChain
	st.SubTables = subTables
	st.MaxDepth = maxDepth
	return st
}

func (d *Directory) accountedBytesLocked() int64 {
	var bytes int64 = int64(unsafe.Sizeof(node{}))*int64(d.root.total) + d.nameBytes
	d.walkTables(&d.root, func(t *table) {
		bytes += int64(unsafe.Sizeof(table{})) + int64(unsafe.Sizeof(bucket{}))*int64(len(t.buckets))
	})
	return bytes
}

// Snapshot 返回名字到节点号的完整拷贝，主要用于差分测试与验收回读。
func (d *Directory) Snapshot() map[string]int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make(map[string]int, d.root.total)
	d.walkNodes(&d.root, func(n *node) bool {
		out[n.name] = n.inode
		return true
	})
	return out
}

// Range 在持读锁期间按任意顺序遍历所有目录项；fn 返回 false 可提前停止。
// 注意 fn 内不得再调用 Directory 的方法（读锁不可重入）。
func (d *Directory) Range(fn func(name string, inode int) bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	stop := false
	d.walkNodes(&d.root, func(n *node) bool {
		if stop {
			return false
		}
		if !fn(n.name, n.inode) {
			stop = true
			return false
		}
		return true
	})
}

func (d *Directory) walkTables(t *table, fn func(*table)) {
	fn(t)
	for i := range t.buckets {
		if t.buckets[i].sub != nil {
			d.walkTables(t.buckets[i].sub, fn)
		}
	}
}

func (d *Directory) walkNodes(t *table, fn func(*node) bool) bool {
	for i := range t.buckets {
		b := &t.buckets[i]
		if b.sub != nil {
			if !d.walkNodes(b.sub, fn) {
				return false
			}
			continue
		}
		for n := b.head; n != nil; n = n.next {
			if !fn(n) {
				return false
			}
		}
	}
	return true
}
