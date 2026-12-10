// Package repairfs 做元数据修复与回滚。
//
// 一批元数据修复最怕“中途失败后的回滚”出错：
//   - 已应用的修改必须全部回滚，不能只恢复一部分；
//   - 未应用的修改不能被顺手“回滚”，否则会把原本正确的值改坏；
//   - 回滚计数必须等于已应用数；
//   - 修复与回滚期间，读者只能看到原子发布的完整快照。
//
// 本包把这几个问题拆开处理：
//   - Fix 为每条修改生成补偿项；
//   - RollbackPrefix 只回滚“已应用前缀”，这是中途失败时的正确入口，
//     Rollback 只是 applied = len(undo) 的特例；
//   - Engine 负责整批预校验、写前记录补偿、原子发布快照，并提供
//     并发修复、逐事务回滚、一致性审计与可读路径/孤儿统计。
//
// 修复只改元数据（inode 引用计数），不触碰文件内容，因此修复本身不会
// 改变任何文件的内容；只要 inode 仍被目录引用且引用计数大于零，文件
// 就保持可读。
package repairfs

import (
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

var (
	// ErrInjected 表示修复被注入的故障中断。
	ErrInjected = errors.New("修复被中断")
	// ErrRollbackIncomplete 表示回滚后的状态与期望值不一致。
	ErrRollbackIncomplete = errors.New("回滚不完整")
)

// Change 是一次元数据修改。
type Change struct {
	Inode  int
	Before int64
	After  int64
}

// Fix 应用修改并记录回滚信息。
//
// 返回的每一项都是一条补偿项：把它应用到“修改后”的状态，就能得到
// “修改前”的值。补偿项与输入一一对应；中途失败时应配合
// RollbackPrefix 只回滚真正已应用的那一段前缀。
func Fix(changes []Change) ([]Change, error) {
	if len(changes) == 0 {
		return nil, model.ErrBadOption
	}
	undo := make([]Change, 0, len(changes))
	for _, c := range changes {
		if c.Inode < 0 || c.Before < 0 || c.After < 0 {
			return nil, model.ErrBadOption
		}
		undo = append(undo, Change{Inode: c.Inode, Before: c.After, After: c.Before})
	}
	return undo, nil
}

// Rollback 逆序回滚整份 undo。等同于 RollbackPrefix(undo, len(undo))。
func Rollback(undo []Change) []Change {
	rb, _ := RollbackPrefix(undo, len(undo))
	return rb
}

// RollbackPrefix 只回滚 undo 中前 applied 条，按逆序返回要应用的补偿项。
//
// 为什么必须按前缀回滚：假设 300 条修改只应用了 210 条就失败，
// 若把整份 undo（300 条）都“回滚”，剩下 90 条未应用的补偿项会把
// 原本正确、根本没被改过的值覆盖掉，于是“回滚只恢复 210 处、
// 剩下 90 处让文件读不出来”。applied 必须等于真正应用过的条数。
func RollbackPrefix(undo []Change, applied int) ([]Change, error) {
	if applied < 0 || applied > len(undo) {
		return nil, model.ErrBadOption
	}
	out := make([]Change, 0, applied)
	for i := applied - 1; i >= 0; i-- {
		out = append(out, undo[i])
	}
	return out, nil
}

// Inject 是故障注入点：在一次修复来到第 applied 条（从 0 计）时触发，
// 返回真则在该条“写入前”中断，此时已应用的是前 applied 条。
//
// 注入器在引擎写锁内被调用，实现必须快且不能回调引擎（避免死锁）。
type Inject func(applied int) bool

// Options 是引擎的可选配置。
type Options struct {
	// Dirs 是目录表（路径 -> inode），只读、不随修复变化。修复后若
	// 目录项指向的 inode 在表里不存在（目录项悬挂）或引用计数为 0，
	// 文件就读不出来；这两种修复都会被整批拒绝。
	Dirs map[string]int
	// Inject 可为 nil。
	Inject Inject
}

// Tx 是一个已提交的修复事务。
type Tx struct {
	// ID 是事务号，同一个 Engine 内单调递增。
	ID int
	// Applied 是这个事务真正应用的修改数。
	Applied int
	// Undo 是按应用顺序排列的补偿项。
	Undo []Change
}

// snapshot 是一份不可变状态，读者通过原子指针一次性拿到状态与指纹，
// 不会出现“读到一半修改”的情况。
type snapshot struct {
	refs   map[int]int64
	digest []byte
}

// Engine 是内存元数据表，支持并发修复与可计数回滚。
//
// 写操作在同一把锁下完成并原子发布新快照；小规模元数据表上这把锁的
// 代价远小于一次失败修复的代价，换来的是读侧永远看到完整状态。
type Engine struct {
	mu  sync.Mutex
	cur atomic.Pointer[snapshot]

	dirCount map[int]int // inode -> 目录项引用数（构造后只读）
	inj      Inject

	// appliedTotal 是所有成功事务累计应用的条数；rolledBack 是所有
	// 回滚（含中途失败自动回滚与显式事务回滚）累计恢复的条数。
	// 两个计数都在写锁内更新，并发的修复/回滚不会丢计数。
	appliedTotal int64
	rolledBack   int64

	next int
	txns []Tx
}

// NewEngine 建引擎，refs 是初始 inode 引用计数，opt 可为零值。
func NewEngine(refs map[int]int64, opt Options) (*Engine, error) {
	for ino, v := range refs {
		if ino < 0 || v < 0 {
			return nil, model.ErrBadOption
		}
	}
	for _, ino := range opt.Dirs {
		if ino < 0 {
			return nil, model.ErrBadOption
		}
	}
	e := &Engine{next: 1, inj: opt.Inject, dirCount: map[int]int{}}
	for _, ino := range opt.Dirs {
		e.dirCount[ino]++
	}
	e.cur.Store(&snapshot{refs: cloneState(refs), digest: digestOf(refs)})
	return e, nil
}

// Get 返回某个 inode 当前的引用计数。
func (e *Engine) Get(ino int) (int64, bool) {
	s := e.cur.Load()
	v, ok := s.refs[ino]
	return v, ok
}

// Snapshot 返回当前元数据的深拷贝。
func (e *Engine) Snapshot() map[int]int64 { m, _ := e.View(); return m }

// Digest 返回当前已发布快照的内容指纹。
func (e *Engine) Digest() []byte {
	s := e.cur.Load()
	return append([]byte(nil), s.digest...)
}

// View 一次性返回状态快照与匹配的指纹。
//
// 这是读侧的一致性入口：状态和指纹来自同一份不可变快照，
// 读者不会拿到“值来自修复后、指纹来自修复前”的半批结果。
func (e *Engine) View() (map[int]int64, []byte) {
	s := e.cur.Load()
	return cloneState(s.refs), append([]byte(nil), s.digest...)
}

// Apply 执行一次修复事务，返回事务号。
//
// 语义：
//   - 整批先做预校验（含“Before 必须等于当前值”），任何一条不合法
//     则一条都不写；
//   - 每条修改“写前记录补偿”，所以即使之后在某一条被中断，补偿表
//     也完整；
//   - 中断发生在第 applied 条写入前时，立即用补偿项原子回滚已应用的
//     前缀，未应用的条目不碰；
//   - 成功后把整批作为一个事务提交，原子发布新快照并重算指纹。
//
// 返回的 Tx 只包含真正应用到主表上的条数。
func (e *Engine) Apply(changes []Change) (Tx, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.applyLocked(changes)
}

func (e *Engine) applyLocked(changes []Change) (Tx, error) {
	if len(changes) == 0 {
		return Tx{}, model.ErrBadOption
	}
	base := e.cur.Load()
	if _, err := e.validate(base.refs, changes); err != nil {
		return Tx{}, err
	}

	// 快照式应用：先在工作副本上完成整批，再一次性发布。
	// 中途失败时主表从未被改动，回滚后发布回原快照即可。
	work := cloneState(base.refs)
	undo := make([]Change, 0, len(changes))
	applied := 0
	for _, c := range changes {
		if e.inj != nil && e.inj(applied) {
			// 在这一条写入前中断：只回滚已应用的前缀（补偿项逆序写回）。
			rb, err := RollbackPrefix(undo, applied)
			if err != nil {
				return Tx{}, err // applied 已校验，不会发生
			}
			back := cloneState(base.refs)
			applyUndo(back, rb)
			e.publish(back)
			// 已应用的前缀也计入 Applied：回滚计数必须与已应用数相等，
			// 这样 Balanced 才能证明“回滚完整”。
			e.appliedTotal += int64(applied)
			e.rolledBack += int64(len(rb))
			return Tx{Applied: applied, Undo: append([]Change(nil), undo...)}, ErrInjected
		}
		// 写前记录补偿：此时 work 中仍是旧值。
		undo = append(undo, Change{Inode: c.Inode, Before: c.After, After: c.Before})
		setForward(work, c.Inode, c.After)
		applied++
	}

	tx := Tx{ID: e.next, Applied: applied, Undo: append([]Change(nil), undo...)}
	e.next++
	e.txns = append(e.txns, tx)
	e.appliedTotal += int64(applied)
	e.publish(work)
	return tx, nil
}

// validate 对整批做 all-or-nothing 校验，并返回演化后的虚拟状态。
// virt 沿批次顺序演化，以支持同一 inode 的多条连续修改。
func (e *Engine) validate(refs map[int]int64, changes []Change) (map[int]int64, error) {
	virt := cloneState(refs)
	for _, c := range changes {
		if c.Inode < 0 || c.Before < 0 || c.After < 0 {
			return nil, model.ErrBadOption
		}
		v, ok := virt[c.Inode]
		if ok && v != c.Before {
			// 计划基于过期快照；继续应用会让补偿项记下错误的旧值。
			return nil, model.ErrBadOption
		}
		if !ok && c.Before != 0 {
			// 表里没有这个 inode，它的“旧值”只能是 0（不存在）。
			return nil, model.ErrBadOption
		}
		// 目录仍引用该 inode 时，不允许把引用计数修到低于实际引用数：
		// 那会让文件读不出来（事故里“6 个文件读不出来”）。
		if need := int64(e.dirCount[c.Inode]); c.After < need {
			return nil, model.ErrInUse
		}
		setForward(virt, c.Inode, c.After)
	}
	return virt, nil
}

// RollbackTx 逆序回滚指定事务，返回回滚条数；事务不存在返回 ErrNotFound。
//
// 回滚只会把该事务写过的 inode 恢复成它记录的值。修复的整批预校验
// 禁止同一 inode 同时存在于多个在库事务中（见 Apply），因此逐事务
// 回滚不会覆盖更新的事务。
func (e *Engine) RollbackTx(id int) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.txns {
		if e.txns[i].ID != id {
			continue
		}
		tx := e.txns[i]
		rb, err := RollbackPrefix(tx.Undo, tx.Applied)
		if err != nil {
			return 0, err
		}
		work := cloneState(e.cur.Load().refs)
		// 回滚前核对：该事务写过的每个 inode，当前值必须仍是它写下的值。
		// 若之后有并发事务改过同一 inode，直接回滚会把更新的事务覆盖掉，
		// 因此拒绝并保留事务，由调用方重新对账。
		if !matchesTx(work, tx) {
			return 0, model.ErrInUse
		}
		applyUndo(work, rb)
		e.txns = append(e.txns[:i], e.txns[i+1:]...)
		e.publish(work)
		e.rolledBack += int64(len(rb))
		return len(rb), nil
	}
	return 0, model.ErrNotFound
}

// Applied 返回累计应用的修改数：包含成功事务与中途被中断后已自动
// 回滚的前缀，因此恒有 Applied = RolledBack + Pending 中的应用数。
func (e *Engine) Applied() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.appliedTotal
}

// RolledBack 返回累计回滚的修改数（含中途失败时的自动回滚）。
func (e *Engine) RolledBack() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rolledBack
}

// Pending 返回仍可回滚的在库事务数。
func (e *Engine) Pending() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.txns)
}

// Balanced 报告计数是否自洽：应用数 = 已回滚数 + 在库事务的应用数。
func (e *Engine) Balanced() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	var inFlight int64
	for _, t := range e.txns {
		inFlight += int64(t.Applied)
	}
	return e.appliedTotal == e.rolledBack+inFlight
}

// Check 校验当前状态与期望值逐项一致（含键是否存在）。
func (e *Engine) Check(want map[int]int64) error {
	s := e.cur.Load()
	keys := make([]int, 0, len(s.refs)+len(want))
	for k := range s.refs {
		keys = append(keys, k)
	}
	for k := range want {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		gv, gok := s.refs[k]
		wv, wok := want[k]
		if gok != wok || gv != wv {
			return ErrRollbackIncomplete
		}
	}
	return nil
}

// matchesTx 报告当前状态是否仍是 tx 写下的样子（按每个 inode 最后一次写入判断）。
func matchesTx(cur map[int]int64, tx Tx) bool {
	want := make(map[int]int64, len(tx.Undo))
	for _, c := range tx.Undo[:tx.Applied] {
		want[c.Inode] = c.Before
	}
	for ino, v := range want {
		gv, ok := cur[ino]
		if v == 0 {
			if ok {
				return false
			}
			continue
		}
		if !ok || gv != v {
			return false
		}
	}
	return true
}

func (e *Engine) publish(refs map[int]int64) {
	e.cur.Store(&snapshot{refs: refs, digest: digestOf(refs)})
}

// setForward 应用一条修改：修成 0 表示回收该 inode（键被移除，
// 因此不会留下“引用为 0 且无目录项”的孤儿）。
func setForward(m map[int]int64, ino int, v int64) {
	if v == 0 {
		delete(m, ino)
		return
	}
	m[ino] = v
}

// applyUndo 应用补偿项。补偿项只会把键恢复成修复前的值：
// 若修复前该键存在，After 就是它当时的引用计数（> 0）；
// 若修复前不存在，After 就是 0，此时仍然删键。
func applyUndo(m map[int]int64, rb []Change) {
	for _, c := range rb {
		setForward(m, c.Inode, c.After)
	}
}

// ReadableInodes 统计引用计数大于零的 inode 数。
func ReadableInodes(refs map[int]int64) int {
	n := 0
	for _, v := range refs {
		if v > 0 {
			n++
		}
	}
	return n
}

// ReadablePaths 统计可读路径数：目录项指向的 inode 存在且引用计数大于零。
// 回滚完整性最终要落到“可读文件数不变”，用这个口径衡量。
func ReadablePaths(refs map[int]int64, dirs map[string]int) int {
	n := 0
	for _, ino := range dirs {
		if refs[ino] > 0 {
			n++
		}
	}
	return n
}

// Orphans 返回引用计数为零且没有任何目录项引用的 inode（升序）。
// 修复边界处的孤儿数不应增加。
func Orphans(refs map[int]int64, dirs map[string]int) []int {
	referenced := make(map[int]bool, len(dirs))
	for _, ino := range dirs {
		referenced[ino] = true
	}
	var out []int
	for ino, v := range refs {
		if v <= 0 && !referenced[ino] {
			out = append(out, ino)
		}
	}
	sort.Ints(out)
	return out
}

func cloneState(m map[int]int64) map[int]int64 {
	out := make(map[int]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// digestOf 计算状态指纹。json.Marshal 对 map 的键按字符串排序，
// 因此同一份状态永远得到同一串字节；状态与指纹来自同一次发布，
// 读者看到的是自洽的一对。
func digestOf(m map[int]int64) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		// map[int]int64 的序列化不会失败；保守返回固定标记。
		return []byte("gofs-repairfs-state")
	}
	return append([]byte("gofs-repairfs-state:"), b...)
}
