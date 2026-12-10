package audit

import (
	"sync"
	"testing"
)

// TestRecordContiguousUnderConcurrency 是题面核心事故的回归测试：
// 16 个 goroutine 并发经 Record 写入 32000 条，序号必须全局连续无断点，
// 每条记录都能按序号回溯且内容一致，每个 inode 计数精确。
func TestRecordContiguousUnderConcurrency(t *testing.T) {
	const (
		workers   = 16
		perWorker = 2000
		total     = workers * perWorker
	)
	l := New()

	var wg sync.WaitGroup
	var mu sync.Mutex
	all := make([]Op, 0, total)
	workerOps := make([][]Op, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ino := w + 1 // 每个 worker 固定一个 inode，便于逐笔核对
			local := make([]Op, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				op, err := l.Record(ino, "change")
				if err != nil {
					t.Errorf("Record 失败：%v", err)
					return
				}
				local = append(local, op)
			}
			workerOps[w] = local
			mu.Lock()
			all = append(all, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()

	if l.Len() != total {
		t.Fatalf("记录总数应为 %d，实际 %d", total, l.Len())
	}
	if gaps, missing := l.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("并发写入后断点=%d 缺失=%d，要求均为 0", gaps, missing)
	}
	if got := l.Gaps(); got != 0 {
		t.Fatalf("Gaps=%d，要求 0", got)
	}
	if m := l.Missing(); len(m) != 0 {
		t.Fatalf("Missing=%v，要求为空", m)
	}
	if l.MaxSeq() != total {
		t.Fatalf("MaxSeq=%d，要求 %d", l.MaxSeq(), total)
	}

	// 全局序号 1..total 每个都能回溯到且内容与写入返回值完全一致。
	wantBySeq := make(map[int]Op, total)
	for _, o := range all {
		wantBySeq[o.Seq] = o
	}
	if len(wantBySeq) != total {
		t.Fatalf("返回序号去重后只有 %d 个，要求 %d（存在序号重复/丢失）", len(wantBySeq), total)
	}
	for seq := 1; seq <= total; seq++ {
		want, ok := wantBySeq[seq]
		if !ok {
			t.Fatalf("序号 %d 在写入结果中不存在", seq)
		}
		got, ok := l.BySeq(seq)
		if !ok {
			t.Fatalf("按序号 %d 回溯不到记录（240 次找不到对应项同类故障）", seq)
		}
		if got != want {
			t.Fatalf("序号 %d 内容不一致：回溯=%+v 写入=%+v", seq, got, want)
		}
	}

	// 每个 inode 的计数与回溯链精确匹配。
	for w := 0; w < workers; w++ {
		ino := w + 1
		if c := l.Count(ino); c != perWorker {
			t.Fatalf("inode %d 计数=%d，要求 %d", ino, c, perWorker)
		}
		trace := l.Trace(ino)
		if len(trace) != perWorker {
			t.Fatalf("inode %d 回溯条数=%d，要求 %d", ino, len(trace), perWorker)
		}
		// 同一 worker 的序号严格递增，且内容即该 worker 拿到的记录。
		for i, op := range workerOps[w] {
			if trace[i] != op {
				t.Fatalf("inode %d 回溯第 %d 条内容不一致", ino, i)
			}
			if i > 0 && op.Seq <= workerOps[w][i-1].Seq {
				t.Fatalf("worker %d 序号非递增：%d 后是 %d", w, workerOps[w][i-1].Seq, op.Seq)
			}
		}
	}
	counts := l.Counts()
	sum := 0
	for ino, c := range counts {
		if ino < 1 || ino > workers {
			t.Fatalf("出现意外 inode %d", ino)
		}
		sum += c
	}
	if sum != total {
		t.Fatalf("Counts 求和=%d，要求 %d", sum, total)
	}
}

// TestConcurrentFileLog 验证文件后端下并发写入同样零断点、计数正确、
// 内容一致，并且 Close 重开后全部记录可回溯。
func TestConcurrentFileLog(t *testing.T) {
	const (
		workers   = 8
		perWorker = 1000
		total     = workers * perWorker
	)
	dir := t.TempDir()
	l, err := Open(dir, WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	all := make([]Op, 0, total)
	wantCount := make(map[int]int)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ino := w%4 + 1 // 4 个 inode 共享
			local := make([]Op, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				op, err := l.Record(ino, []string{"create", "rename", "chmod", "unlink"}[i%4])
				if err != nil {
					t.Errorf("Record 失败：%v", err)
					return
				}
				local = append(local, op)
			}
			mu.Lock()
			all = append(all, local...)
			wantCount[ino] += perWorker
			mu.Unlock()
		}(w)
	}
	wg.Wait()

	if gaps, missing := l.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("文件日志并发写入后 gaps=%d missing=%d", gaps, missing)
	}
	for ino, want := range wantCount {
		if got := l.Count(ino); got != want {
			t.Fatalf("inode %d 计数=%d，要求 %d", ino, got, want)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// 重开：段（含可能已压缩的封存段）全部重放，逐条回溯核对。
	l2, err := Open(dir, WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if l2.Len() != total {
		t.Fatalf("重开后记录数=%d，要求 %d", l2.Len(), total)
	}
	if gaps, missing := l2.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("重开后 gaps=%d missing=%d", gaps, missing)
	}
	for _, o := range all {
		got, ok := l2.BySeq(o.Seq)
		if !ok {
			t.Fatalf("重开后序号 %d 回溯缺失", o.Seq)
		}
		if got != o {
			t.Fatalf("重开后序号 %d 内容不一致：%+v vs %+v", o.Seq, got, o)
		}
	}
	for ino, want := range wantCount {
		if got := l2.Count(ino); got != want {
			t.Fatalf("重开后 inode %d 计数=%d，要求 %d", ino, got, want)
		}
	}
}

// TestCheckSemanticsOnLegacyJumps 锁定骨架显式序号 API 的断点语义：
// 1,2 后接 2 被拒，接 5 允许并产生 1 个断点、2 个缺失序号。
func TestCheckSemanticsOnLegacyJumps(t *testing.T) {
	l := &Log{}
	if !l.Append(Op{Inode: 1, Seq: 1}) || !l.Append(Op{Inode: 1, Seq: 2}) {
		t.Fatal("前两条应追加成功")
	}
	if l.Append(Op{Inode: 2, Seq: 2}) {
		t.Fatal("序号不递增应拒绝")
	}
	if !l.Append(Op{Inode: 2, Seq: 5}) {
		t.Fatal("跳跃序号应允许")
	}
	if g := l.Gaps(); g != 1 {
		t.Fatalf("Gaps=%d，要求 1", g)
	}
	if gaps, missing := l.Check(); gaps != 1 || missing != 2 {
		t.Fatalf("Check=(%d,%d)，要求 (1,2)", gaps, missing)
	}
	want := []int{3, 4}
	got := l.Missing()
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Missing=%v，要求 %v", got, want)
	}
	if _, ok := l.BySeq(3); ok {
		t.Fatal("序号 3 不应存在")
	}
	if o, ok := l.BySeq(5); !ok || o.Inode != 2 {
		t.Fatalf("序号 5 回溯错误：%+v %v", o, ok)
	}
}

// TestInvalidInputsAndClosed 覆盖错误分支。
func TestInvalidInputsAndClosed(t *testing.T) {
	l := New()
	if l.Append(Op{Inode: -1, Seq: 1}) {
		t.Fatal("负 inode 应拒绝")
	}
	if l.Append(Op{Inode: 1, Seq: 0}) {
		t.Fatal("Seq=0 应拒绝")
	}
	if _, err := l.Record(-1, "x"); err == nil {
		t.Fatal("Record 负 inode 应返回错误")
	}
	if _, err := l.Record(1, "ok"); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if l.Append(Op{Inode: 1, Seq: 2}) {
		t.Fatal("Close 后 Append 应失败")
	}
	if _, err := l.Record(1, "x"); err != ErrClosed {
		t.Fatalf("Close 后 Record 应返回 ErrClosed，实际 %v", err)
	}
	if err := l.Close(); err != nil { // 幂等
		t.Fatalf("Close 应幂等：%v", err)
	}
	// 纯内存日志的 DiskUsage 为 0、Segments 为 nil。
	if l.DiskUsage() != 0 {
		t.Fatal("内存日志 DiskUsage 应为 0")
	}
}
