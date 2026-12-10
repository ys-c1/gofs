// Package inode 管理 inode 分配、回收与引用计数。
//
// 事故形态：并发创建 10000 个文件时，旧 Table 是“无锁切片 + 先扫描
// InUse 再置位 + used 计数自增”的裸实现。多个分配者在同一临界区之外
// 同时看到同一个空闲槽位，于是：
//   - 同一个 inode 被分配给多个文件（重复分配），used 计数还会因丢失
//     更新而与真实 InUse 槽位漂移，表现为“创建 10000 个文件，可用
//     inode 却少了 10300”；
//   - 删除路径上 Drop/释放与分配竞争，部分 inode 的 InUse/used 没有被
//     正确回退，10000 个文件删除后只回收 9400 个，永久泄漏 900 个。
//
// 并发模型：Table 的全部状态（nodes、空闲栈、used 与统计）都在同一把
// 互斥锁内访问。Alloc 的“找空闲 + 置位 + 计数”、Drop 的“减引用 +
// 归零释放 + 计数回退”都是原子临界区，因此：
//   - 并发 Alloc 绝不会拿到同一个 inode；
//   - used 始终等于 InUse 节点数，也始终等于 Total-len(free)；
//   - 引用归零的 inode 立即回到空闲栈，可被后续分配复用，静止点
//     Audit 必须返回空。
//
// 持久化：EncodeState/DecodeState 用带 CRC32 的定长帧序列化 inode 表
// 权威状态；配合上层 internal/inode.FS 的目录快照，重启后可用计数可与
// 磁盘上的目录内容独立对账。
package inode

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"sync"

	"gofs/internal/model"
)

// Node 是 inode 记录。
type Node struct {
	ID    int
	Size  int64
	Refs  int
	InUse bool
}

// Stats 是 Table 的运行计数快照，所有计数只在持锁时更新。
type Stats struct {
	Allocs    int64 // Alloc 成功次数
	Releases  int64 // 引用归零、inode 真正回到空闲池的次数
	AllocFail int64 // 无空闲 inode 导致的 Alloc 失败次数
	Grabs     int64 // Grab 成功次数
	Drops     int64 // Drop 调用且节点处于在用状态的次数
}

// Table 是并发安全的 inode 表。所有方法均可被多个 goroutine 并发调用。
type Table struct {
	mu    sync.Mutex
	nodes []Node
	// free 是当前空闲 inode 编号栈；pop 分配、push 回收。
	// 不变量：len(free) + used == len(nodes)，且 free 与 !InUse 一一对应。
	free  []int
	used  int
	stats Stats
}

// NewTable 建表，n 个 inode 全部空闲，编号 0..n-1（0 号在本包语义下
// 与其他编号一样可分配；目录根 inode 0 的约定属于上层 dir/fs）。
func NewTable(n int) *Table {
	if n <= 0 {
		n = 1
	}
	t := &Table{nodes: make([]Node, n), free: make([]int, 0, n)}
	for i := range t.nodes {
		t.nodes[i].ID = i
		t.free = append(t.free, i)
	}
	return t
}

// Total 返回 inode 总数。
func (t *Table) Total() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.nodes)
}

// Used 返回已用 inode 数。它是锁内维护的权威计数，与实际 InUse 槽位
// 严格一致（见 Audit）。
func (t *Table) Used() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.used
}

// Available 返回可用（空闲）inode 数。
func (t *Table) Available() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.nodes) - t.used
}

// Stats 返回运行计数快照。
func (t *Table) Stats() Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stats
}

// Alloc 分配一个空闲 inode，引用计数置 1。查找与占用在同一临界区内
// 完成，并发调用不会重复分配；表满时返回 model.ErrNoSpace 且不改变状态。
func (t *Table) Alloc() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.free) == 0 {
		t.stats.AllocFail++
		return 0, model.ErrNoSpace
	}
	id := t.free[len(t.free)-1]
	t.free = t.free[:len(t.free)-1]
	n := &t.nodes[id]
	n.InUse = true
	n.Refs = 1
	n.Size = 0
	t.used++
	t.stats.Allocs++
	return id, nil
}

// Grab 增加引用；节点必须在用。
func (t *Table) Grab(id int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return model.ErrNotFound
	}
	t.nodes[id].Refs++
	t.stats.Grabs++
	return nil
}

// Drop 减少引用，归零后释放 inode 回空闲池并回退 used。
// 对已释放/非法 id 调用返回 model.ErrNotFound，不会重复回收。
func (t *Table) Drop(id int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return model.ErrNotFound
	}
	t.nodes[id].Refs--
	t.stats.Drops++
	if t.nodes[id].Refs <= 0 {
		t.nodes[id].InUse = false
		t.nodes[id].Refs = 0
		t.nodes[id].Size = 0
		t.used--
		t.free = append(t.free, id)
		t.stats.Releases++
	}
	return nil
}

// Get 返回节点副本；未在用返回 model.ErrNotFound。
func (t *Table) Get(id int) (Node, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id < 0 || id >= len(t.nodes) || !t.nodes[id].InUse {
		return Node{}, model.ErrNotFound
	}
	return t.nodes[id], nil
}

// Audit 在操作静止点核对表内不变量，返回问题描述列表；空列表表示一致。
// 它是“泄漏为 0”的表级判据：计数、InUse 槽位、空闲栈三者必须完全对账。
// 并发进行中调用可能读到瞬时差异，严格对账应在 WaitGroup 静止点进行。
func (t *Table) Audit() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var problems []string

	inUseCount := 0
	freeSeen := make(map[int]int, len(t.free))
	for id := range t.nodes {
		if t.nodes[id].InUse {
			inUseCount++
			if t.nodes[id].Refs <= 0 {
				problems = append(problems, fmt.Sprintf("inode %d 标记在用但引用数为 %d", id, t.nodes[id].Refs))
			}
		}
	}
	if t.used != inUseCount {
		problems = append(problems, fmt.Sprintf("used 计数 %d 与 InUse 节点数 %d 不一致（计数漂移/泄漏）", t.used, inUseCount))
	}
	if len(t.free) != len(t.nodes)-t.used {
		problems = append(problems, fmt.Sprintf("空闲栈长度 %d 与 Total-used=%d 不一致", len(t.free), len(t.nodes)-t.used))
	}
	for _, id := range t.free {
		if id < 0 || id >= len(t.nodes) {
			problems = append(problems, fmt.Sprintf("空闲栈含非法编号 %d", id))
			continue
		}
		freeSeen[id]++
		if t.nodes[id].InUse {
			problems = append(problems, fmt.Sprintf("inode %d 在空闲栈中却标记 InUse（重复回收）", id))
		}
	}
	for id, c := range freeSeen {
		if c > 1 {
			problems = append(problems, fmt.Sprintf("inode %d 在空闲栈中出现 %d 次", id, c))
		}
	}
	for id := range t.nodes {
		if !t.nodes[id].InUse && freeSeen[id] == 0 {
			problems = append(problems, fmt.Sprintf("空闲 inode %d 不在空闲栈中（不可再分配，等同于泄漏）", id))
		}
	}
	return problems
}

// stateMagic 是 inode 表状态帧魔数。
var stateMagic = [8]byte{'G', 'O', 'F', 'S', 'I', 'N', '0', '1'}

const (
	stateVersion = uint16(1)
	stateFixed   = 8 + 2 + 4 + 4 // magic + version + n + used
	stateRecSize = 4 + 4 + 8     // id + refs + size
	stateCRCSize = 4
)

// EncodeState 序列化 inode 表权威状态。只记录在用节点（空闲集合可由
// 编号全集减去在用集合重建），帧尾附 CRC32-IEEE。
func (t *Table) EncodeState() []byte {
	t.mu.Lock()
	used := make([]Node, 0, t.used)
	for i := range t.nodes {
		if t.nodes[i].InUse {
			used = append(used, t.nodes[i])
		}
	}
	n := len(t.nodes)
	t.mu.Unlock()

	body := make([]byte, 0, stateFixed+stateRecSize*len(used))
	body = append(body, stateMagic[:]...)
	body = binary.LittleEndian.AppendUint16(body, stateVersion)
	body = binary.LittleEndian.AppendUint32(body, uint32(n))
	body = binary.LittleEndian.AppendUint32(body, uint32(len(used)))
	for i := range used {
		body = binary.LittleEndian.AppendUint32(body, uint32(used[i].ID))
		body = binary.LittleEndian.AppendUint32(body, uint32(used[i].Refs))
		body = binary.LittleEndian.AppendUint64(body, uint64(used[i].Size))
	}
	out := make([]byte, 0, len(body)+stateCRCSize)
	out = append(out, body...)
	out = binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(body))
	return out
}

// DecodeState 解析 EncodeState 产生的帧并重建 Table。魔数/版本/长度/CRC
// 任一不符都返回 model.ErrCorrupt，绝不返回半张表。
func DecodeState(b []byte) (*Table, error) {
	if len(b) < stateFixed+stateCRCSize {
		return nil, model.ErrCorrupt
	}
	if string(b[:8]) != string(stateMagic[:]) {
		return nil, model.ErrCorrupt
	}
	wantCRC := binary.LittleEndian.Uint32(b[len(b)-4:])
	if crc32.ChecksumIEEE(b[:len(b)-4]) != wantCRC {
		return nil, model.ErrCorrupt
	}
	ver := binary.LittleEndian.Uint16(b[8:10])
	if ver != stateVersion {
		return nil, model.ErrCorrupt
	}
	n := int(binary.LittleEndian.Uint32(b[10:14]))
	usedN := int(binary.LittleEndian.Uint32(b[14:18]))
	wantLen := stateFixed + stateRecSize*usedN + stateCRCSize
	if n <= 0 || usedN < 0 || len(b) != wantLen {
		return nil, model.ErrCorrupt
	}

	t := NewTable(n) // 初始全部在 free 中
	usedIDs := make(map[int]bool, usedN)
	off := stateFixed
	for i := 0; i < usedN; i++ {
		id := int(binary.LittleEndian.Uint32(b[off : off+4]))
		refs := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		size := int64(binary.LittleEndian.Uint64(b[off+8 : off+16]))
		off += stateRecSize
		if id < 0 || id >= n || usedIDs[id] {
			return nil, model.ErrCorrupt
		}
		usedIDs[id] = true
		if refs < 1 {
			refs = 1
		}
		t.nodes[id].InUse = true
		t.nodes[id].Refs = refs
		t.nodes[id].Size = size
	}
	t.used = usedN
	t.free = t.free[:0]
	for id := 0; id < n; id++ {
		if !usedIDs[id] {
			t.free = append(t.free, id)
		}
	}
	if problems := t.Audit(); len(problems) != 0 {
		return nil, model.ErrCorrupt
	}
	return t, nil
}
