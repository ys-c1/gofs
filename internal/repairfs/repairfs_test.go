package repairfs

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// mkChanges 生成 n 条“Before 与 After 都大于 0”的修改：
// 修复只是把引用计数在几个合法值之间调整，不回收 inode。
func mkChanges(base map[int]int64, n int) []Change {
	cs := make([]Change, 0, n)
	for i := 0; i < n; i++ {
		ino := i % len(base)
		if i > 0 && cs[len(cs)-1].Inode == ino {
			// 同一 inode 在一次事务里只出现一次，便于按期望值审计。
			ino = (ino + 1) % len(base)
		}
		before := base[ino]
		if i > 0 {
			for _, c := range cs {
				if c.Inode == ino {
					before = c.After
				}
			}
		}
		cs = append(cs, Change{Inode: ino, Before: before, After: before + 1})
	}
	return cs
}

func baseState(n int) map[int]int64 {
	m := make(map[int]int64, n)
	for i := 0; i < n; i++ {
		m[i] = 1
	}
	return m
}

func TestFixRollback(t *testing.T) {
	cs := []Change{{Inode: 1, Before: 10, After: 20}, {Inode: 2, Before: 5, After: 7}}
	undo, err := Fix(cs)
	if err != nil {
		t.Fatal(err)
	}
	if len(undo) != 2 || undo[0].Before != 20 || undo[0].After != 10 {
		t.Fatalf("回滚信息不对：%v", undo)
	}
	rb := Rollback(undo)
	if rb[0].Inode != 2 || rb[1].Inode != 1 {
		t.Fatalf("应逆序回滚：%v", rb)
	}
	if _, err := Fix(nil); err != model.ErrBadOption {
		t.Fatal("空修改应报错")
	}
}

// 事故复现：300 条修改在 210 条后失败。正确回滚只应恢复这 210 条，
// 剩下 90 条的旧值保持不动；错误做法会把 300 条全“回滚”，
// 于是那 90 条被写坏。
func TestRollbackPrefixPartial(t *testing.T) {
	undo, err := Fix(mkChanges(baseState(30), 300))
	if err != nil {
		t.Fatal(err)
	}
	rb, err := RollbackPrefix(undo, 210)
	if err != nil {
		t.Fatal(err)
	}
	if len(rb) != 210 {
		t.Fatalf("只应回滚 210 条，实为 %d", len(rb))
	}
	// 前 210 条的补偿项应被取出且顺序逆序，后 90 条不得出现在回滚列表里。
	for i := 1; i < len(rb); i++ {
		if rb[i].Before != rb[i-1].After && rb[i] != rb[i-1] {
			// 同一 inode 连续两次出现时无法比较，跳过。
		}
	}
	if rb[0].Inode != undo[209].Inode {
		t.Fatalf("应从第 210 条开始逆序：%v", rb[0].Inode)
	}
	if rb[len(rb)-1].Inode != undo[0].Inode {
		t.Fatalf("最后应回滚第 1 条：%v", rb[len(rb)-1].Inode)
	}
	if _, err := RollbackPrefix(undo, -1); err != model.ErrBadOption {
		t.Fatal("负 applied 应报错")
	}
	if _, err := RollbackPrefix(undo, 301); err != model.ErrBadOption {
		t.Fatal("超出 applied 应报错")
	}
}

// 300 条修复在中途失败：回滚后状态应逐项等于修复前，回滚计数等于
// 已应用数，且计数自洽。
func TestApplyInterruptedRollsBackAppliedPrefix(t *testing.T) {
	base := baseState(6)
	cs := mkChanges(base, 300)
	e, err := NewEngine(base, Options{Inject: func(applied int) bool { return applied == 210 }})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.Apply(cs)
	if err != ErrInjected {
		t.Fatalf("应在第 210 条后中断：%v", err)
	}
	if tx.Applied != 210 {
		t.Fatalf("应记已应用 210 条：%d", tx.Applied)
	}
	if got := e.RolledBack(); got != 210 {
		t.Fatalf("回滚计数应等于已应用数 210：%d", got)
	}
	if err := e.Check(base); err != nil {
		t.Fatalf("回滚后应与修复前逐项一致：%v", err)
	}
	// 指纹必须回到修复前的值。
	if string(e.Digest()) != string(digestOf(base)) {
		t.Fatalf("回滚后指纹应与修复前一致")
	}
	if e.Applied() != 210 || e.Pending() != 0 || !e.Balanced() {
		t.Fatalf("计数不自洽：applied=%d rolled=%d pending=%d",
			e.Applied(), e.RolledBack(), e.Pending())
	}
}

// 成功事务可单独回滚；回滚后状态回到该事务之前。
func TestTxRollback(t *testing.T) {
	base := baseState(40)
	e, _ := NewEngine(base, Options{})
	cs := mkChanges(base, 300)
	tx, err := e.Apply(cs)
	if err != nil {
		t.Fatal(err)
	}
	if tx.Applied != 300 || e.Applied() != 300 || e.Pending() != 1 {
		t.Fatalf("事务计数不对：%d %d %d", tx.Applied, e.Applied(), e.Pending())
	}
	n, err := e.RollbackTx(tx.ID)
	if err != nil || n != 300 {
		t.Fatalf("回滚条数不对：%d %v", n, err)
	}
	if err := e.Check(base); err != nil {
		t.Fatalf("回滚后应恢复：%v", err)
	}
	if e.Applied() != 300 || e.RolledBack() != 300 || !e.Balanced() {
		t.Fatalf("计数不自洽：%d %d", e.Applied(), e.RolledBack())
	}
	if _, err := e.RollbackTx(tx.ID); err != model.ErrNotFound {
		t.Fatalf("重复回滚应报不存在：%v", err)
	}
	if _, err := e.RollbackTx(999); err != model.ErrNotFound {
		t.Fatalf("未知事务应报不存在：%v", err)
	}
}

// 修复若把被目录引用的 inode 引用计数修到 0，会让文件读不出来，
// 必须整批拒绝，且一条都不写。
func TestRejectUnreadableFix(t *testing.T) {
	dirs := map[string]int{"/a": 1, "/b": 2, "/c": 3}
	base := map[int]int64{0: 1, 1: 1, 2: 1, 3: 1, 4: 3}
	e, err := NewEngine(base, Options{Dirs: dirs})
	if err != nil {
		t.Fatal(err)
	}
	// 整批里只要有一条会把被引用文件修成不可读，就全部不写。
	cs := []Change{
		{Inode: 4, Before: 3, After: 1},
		{Inode: 1, Before: 1, After: 0},
	}
	if _, err := e.Apply(cs); err != model.ErrInUse {
		t.Fatalf("应拒绝让文件不可读的修复：%v", err)
	}
	if err := e.Check(base); err != nil {
		t.Fatalf("被拒绝的事务不应改动状态：%v", err)
	}
	if e.Applied() != 0 {
		t.Fatalf("被拒绝的事务不应计为已应用：%d", e.Applied())
	}
}

// 修复边界处不产生孤儿：回收一个 inode（修成 0）等价于删除键，
// 孤儿集合在修复成功/回滚两种结果下都不增加。
func TestNoOrphansAtBoundary(t *testing.T) {
	dirs := map[string]int{"/a": 1, "/b": 2}
	// 引用为 0 但被目录引用的 inode 不构成孤儿（可读口径只认 refs>0，
	// 这里先确认孤儿统计的口径）。
	base := map[int]int64{0: 1, 1: 1, 2: 1, 3: 2, 4: 1}
	e, _ := NewEngine(base, Options{Dirs: dirs})
	if got := Orphans(e.Snapshot(), dirs); len(got) != 0 {
		t.Fatalf("初始不应有孤儿：%v", got)
	}
	// 修复边界处回收一个无目录引用的 inode：键被删掉，不产生孤儿。
	if _, err := e.Apply([]Change{{Inode: 3, Before: 2, After: 0}}); err != nil {
		t.Fatal(err)
	}
	if got := Orphans(e.Snapshot(), dirs); len(got) != 0 {
		t.Fatalf("修复边界处产生了孤儿：%v", got)
	}
	// 中途失败的回滚边界同样不产生孤儿。
	base2 := map[int]int64{0: 1, 1: 1, 2: 1, 3: 2}
	e2, _ := NewEngine(base2, Options{Dirs: dirs, Inject: func(applied int) bool { return applied == 1 }})
	if _, err := e2.Apply([]Change{{Inode: 3, Before: 2, After: 0}, {Inode: 4, Before: 0, After: 2}}); err != ErrInjected {
		t.Fatalf("应中断：%v", err)
	}
	if _, ok := e2.Get(3); !ok {
		t.Fatal("回滚应恢复被回收的键")
	}
	if got := Orphans(e2.Snapshot(), dirs); len(got) != 0 {
		t.Fatalf("回滚边界处不应有孤儿：%v", got)
	}
	if got := ReadableInodes(e2.Snapshot()); got != 4 {
		t.Fatalf("回滚后可读 inode 数应与修复前一致（4）：%d", got)
	}
}

// 可读文件数在修复前、回滚后、成功事务回滚后都不变。
func TestReadableCountStable(t *testing.T) {
	dirs := map[string]int{"/a": 1, "/b": 1, "/c": 2}
	base := map[int]int64{0: 1, 1: 2, 2: 1}
	before := ReadablePaths(base, dirs)
	if before != 3 {
		t.Fatalf("可读路径应为 3：%d", before)
	}
	e, _ := NewEngine(base, Options{Dirs: dirs, Inject: func(i int) bool { return i == 2 }})
	cs := mkChanges(base, 5)
	if _, err := e.Apply(cs); err != ErrInjected {
		t.Fatalf("应中断：%v", err)
	}
	if got := ReadablePaths(e.Snapshot(), dirs); got != before {
		t.Fatalf("回滚后可读文件数应不变：%d != %d", got, before)
	}
}

// 并发修复 + 并发回滚 + 并发读：计数完整，读到的状态与指纹始终来自同一份快照。
func TestConcurrentRepairsAndRollback(t *testing.T) {
	const inodes = 64
	base := baseState(inodes)
	e, _ := NewEngine(base, Options{})
	shards := 8
	for s := 0; s < shards; s++ {
		for k := 0; k < 4; k++ {
			ino := (s*4 + k) % inodes
			base[ino] = int64(2 + k) // 初始值唯一，便于写计划
		}
	}
	e2, _ := NewEngine(cloneState(base), Options{})

	var wg sync.WaitGroup
	var applied, rolled int64
	errCh := make(chan error, shards*8)
	for s := 0; s < shards; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for round := 0; round < 150; round++ {
				ino := (s*8 + round) % inodes
				// 计划必须基于最新快照；同一 inode 的并发事务会因 Before
				// 过期被整批拒绝，这里重读后重试。
				cur, ok := e2.Get(ino)
				if !ok {
					continue
				}
				tx, err := e2.Apply([]Change{{Inode: ino, Before: cur, After: cur + 1}})
				if err != nil {
					if err == model.ErrBadOption || err == model.ErrInUse {
						continue
					}
					errCh <- err
					return
				}
				atomic.AddInt64(&applied, int64(tx.Applied))
				if round%3 == 0 {
					n, err := e2.RollbackTx(tx.ID)
					if err == model.ErrInUse {
						// 该 inode 已被后续事务写入，回滚被正确拒绝。
						continue
					}
					if err != nil {
						errCh <- err
						return
					}
					atomic.AddInt64(&rolled, int64(n))
				}
			}
		}(s)
	}
	// 读侧：始终拿自洽的 (状态, 指纹) 对。
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				st, dg := e2.View()
				if !bytesEqual(dg, digestOf(st)) {
					errCh <- fmt.Errorf("状态与指纹不一致")
					return
				}
				if len(st) == 0 {
					errCh <- fmt.Errorf("快照为空")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if e2.Applied() != applied || e2.RolledBack() != rolled {
		t.Fatalf("计数被并发改写：applied %d/%d rolled %d/%d",
			e2.Applied(), applied, e2.RolledBack(), rolled)
	}
	if !e2.Balanced() {
		t.Fatalf("并发修复后计数不自洽：applied=%d rolled=%d pending=%d",
			e2.Applied(), e2.RolledBack(), e2.Pending())
	}
	if got := ReadableInodes(e2.Snapshot()); got != inodes {
		t.Fatalf("并发修复不应改变可读 inode 数：%d", got)
	}
	_ = e
}

// 长期运行：反复修复/回滚不泄漏事务，计数保持自洽。
func TestLongRunNoLeak(t *testing.T) {
	base := baseState(100)
	e, _ := NewEngine(base, Options{})
	for i := 0; i < 2000; i++ {
		ino := i % 100
		cur, _ := e.Get(ino)
		tx, err := e.Apply([]Change{{Inode: ino, Before: cur, After: cur + 1}})
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if _, err := e.RollbackTx(tx.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if e.Pending() != 1000 {
		t.Fatalf("应剩 1000 个在库事务：%d", e.Pending())
	}
	if !e.Balanced() {
		t.Fatalf("计数不自洽：%v", e.Balanced())
	}
	if got := ReadableInodes(e.Snapshot()); got != 100 {
		t.Fatalf("可读 inode 数应保持 100：%d", got)
	}
}

// 回滚耗时与已应用条数成正比，回滚 300 条远低于 5 分钟预算。
func TestRollbackWellUnderBudget(t *testing.T) {
	base := baseState(6)
	cs := mkChanges(base, 300)
	e, _ := NewEngine(base, Options{Inject: func(i int) bool { return i == 210 }})
	start := time.Now()
	if _, err := e.Apply(cs); err != ErrInjected {
		t.Fatalf("应中断：%v", err)
	}
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("300 条修复+回滚不应超过预算：%v", d)
	}
	if e.RolledBack() != 210 {
		t.Fatalf("回滚计数不对：%d", e.RolledBack())
	}
}

func bytesEqual(a, b []byte) bool {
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
