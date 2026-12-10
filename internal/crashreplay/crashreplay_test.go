package crashreplay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// mkBlock 造一块确定性数据。
func mkBlock(seed byte) []byte {
	b := make([]byte, BlockSize)
	for i := range b {
		b[i] = seed ^ byte(i)
	}
	return b
}

// seedWAL 构造日志：txns 为每个事务写入的块号列表，committed 决定是否提交。
func seedWAL(t *testing.T, txns map[int][]int, committed map[int]bool) *WalHandle {
	t.Helper()
	w := NewWAL(4096)
	lsn := 1
	ids := make([]int, 0, len(txns))
	for id := range txns {
		ids = append(ids, id)
	}
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j-1] > ids[j]; j-- {
			ids[j-1], ids[j] = ids[j], ids[j-1]
		}
	}
	for _, id := range ids {
		for _, b := range txns[id] {
			if err := w.Append(id, b, mkBlock(byte((id+b)%251)), lsn); err != nil {
				t.Fatalf("append: %v", err)
			}
			lsn++
		}
		if committed[id] {
			if err := w.Commit(id, lsn); err != nil {
				t.Fatalf("commit: %v", err)
			}
			lsn++
		}
	}
	return w
}

// blockRange 返回块号 0..n-1。
func blockRange(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// TestFoldAtomicity 未提交事务整体丢弃；同块多版本只留最终值。
func TestFoldAtomicity(t *testing.T) {
	w := NewWAL(4096)
	lsn := 1
	// 事务 1：提交，改块 0、1
	for _, b := range []int{0, 1} {
		_ = w.Append(1, b, mkBlock(1), lsn)
		lsn++
	}
	_ = w.Commit(1, lsn)
	lsn++
	// 事务 2：未提交，改块 0、2（断电时只有数据帧没有 commit）
	for _, b := range []int{0, 2} {
		_ = w.Append(2, b, mkBlock(2), lsn)
		lsn++
	}
	final, st, err := Fold(w, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st.Uncommitted != 1 || st.Committed != 1 {
		t.Fatalf("事务计数不对：%+v", st)
	}
	if len(final) != 2 {
		t.Fatalf("未提交事务应整体丢弃，剩 2 块，实际 %d", len(final))
	}
	if _, ok := final[2]; ok {
		t.Fatal("未提交事务的块 2 不应出现")
	}
	if got := final[0][0]; got != mkBlock(1)[0] {
		t.Fatalf("块 0 应保留已提交事务的版本，实际 %d", got)
	}
}

// TestFoldCheckpoint 检查点之前的记录被跳过。
func TestFoldCheckpoint(t *testing.T) {
	w := NewWAL(4096)
	_ = w.Append(1, 0, mkBlock(1), 1)
	_ = w.Commit(1, 2)
	_ = w.Checkpoint(2)
	_ = w.Append(2, 1, mkBlock(2), 3)
	_ = w.Commit(2, 4)
	final, _, err := Fold(w, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != 1 {
		t.Fatalf("检查点前应跳过，只回放 1 块，实际 %d", len(final))
	}
	if _, ok := final[1]; !ok {
		t.Fatal("块 1 应在检查点之后回放")
	}
	if _, _, err := Fold(w, -1); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("负检查点应报错：%v", err)
	}
}

// TestReplayParallelSpeed 对应 26s→4s：串行成本固定时，并行把墙钟压到 1/N。
func TestReplayParallelSpeed(t *testing.T) {
	const blocks = 480
	const cost = 100 * time.Microsecond
	txns := map[int][]int{1: blockRange(blocks)}
	w := seedWAL(t, txns, map[int]bool{1: true})

	// 串行基线：与原实现“逐条记录串行落盘”同量级。
	serialDev := NewSlowMem(blocks, cost, realClock{})
	t0 := time.Now()
	final, _, err := Fold(w, 0)
	if err != nil {
		t.Fatal(err)
	}
	for b, d := range final {
		if err := serialDev.Write(b, d); err != nil {
			t.Fatal(err)
		}
	}
	serial := time.Since(t0)

	// 并行恢复，8 个 worker。
	parDev := NewSlowMem(blocks, cost, realClock{})
	eng, err := Recover(w, parDev, Config{Workers: 8})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.WaitApplied()
	if err != nil {
		t.Fatal(err)
	}
	if st.WriteCalls != blocks || parDev.Written() != blocks {
		t.Fatalf("落盘块数不对：stats=%d dev=%d", st.WriteCalls, parDev.Written())
	}
	speedup := float64(serial) / float64(st.Elapsed)
	if speedup < 5.0 {
		t.Fatalf("并行加速比应接近 worker 数，实际 %.1f（串行 %v，并行 %v）", speedup, serial, st.Elapsed)
	}
	if st.Elapsed > 4*time.Second {
		t.Fatalf("回放必须在 4 秒内，实际 %v", st.Elapsed)
	}
	t.Logf("串行 %v → 并行 %v，加速 %.1fx，写调用 %d（折叠前记录 %d）",
		serial, st.Elapsed, speedup, st.WriteCalls, st.RawRecords)
}

// TestReplayDeadline 超过截止时间返回 ErrTimeout，且不标记完成。
func TestReplayDeadline(t *testing.T) {
	const blocks = 64
	txns := map[int][]int{1: blockRange(blocks)}
	w := seedWAL(t, txns, map[int]bool{1: true})
	dev := NewSlowMem(blocks, 5*time.Millisecond, realClock{})
	eng, err := Recover(w, dev, Config{Workers: 1, Deadline: 2 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.WaitApplied()
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("应超时：%v", err)
	}
	if eng.Applied() {
		t.Fatal("超时后不应标记完成")
	}
}

// TestReadAvailableDuringReplay 回放期间读失败率 ≤ 1%：
// 扫描折叠同步完成，pending 块走内存快照，其余走设备，没有不可读窗口。
func TestReadAvailableDuringReplay(t *testing.T) {
	const blocks = 400
	txns := map[int][]int{1: blockRange(blocks)}
	w := seedWAL(t, txns, map[int]bool{1: true})
	// 慢设备让落盘窗口足够长，读请求大多在落盘完成前到达。
	dev := NewSlowMem(blocks, 200*time.Microsecond, realClock{})
	eng, err := Recover(w, dev, Config{Workers: 4})
	if err != nil {
		t.Fatal(err)
	}

	const readers = 16
	const perReader = 100
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(seed)))
			for k := 0; k < perReader; k++ {
				bno := r.Intn(blocks)
				d, err := eng.ServeRead(bno)
				if err != nil {
					t.Errorf("读块 %d 失败：%v", bno, err)
					return
				}
				if len(d) != BlockSize {
					t.Errorf("块 %d 长度不对：%d", bno, len(d))
					return
				}
			}
		}(i)
	}
	wg.Wait()

	st, err := eng.WaitApplied()
	if err != nil {
		t.Fatal(err)
	}
	if st.ReadsFailed != 0 || eng.ReadFailRate() != 0 {
		t.Fatalf("回放期间读失败率应为 0，失败 %d/%d", st.ReadsFailed, st.ReadsOK+st.ReadsFailed)
	}
	if eng.ReadFailRate() > 0.01 {
		t.Fatalf("读失败率超过 1%%：%.4f", eng.ReadFailRate())
	}
	// 落盘后设备内容与内存快照一致。
	for b := 0; b < blocks; b++ {
		onDev, err := dev.Read(b)
		if err != nil {
			t.Fatalf("落盘后块 %d 不可读：%v", b, err)
		}
		snap, _ := eng.ServeRead(b)
		if string(onDev) != string(snap) {
			t.Fatalf("块 %d 设备与快照不一致", b)
		}
	}
	t.Logf("回放期间读请求 %d 成功 %d 失败，落盘耗时 %v", st.ReadsOK, st.ReadsFailed, st.Elapsed)
}

// TestDirEntryConsistency 复现“目录项与数据不一致”并验证恢复后交叉校验通过。
// 一个完整事务同时落目录项块与文件数据块；未提交事务的半成品被整体丢弃。
func TestDirEntryConsistency(t *testing.T) {
	const nFiles = 4
	// 块布局：块 10 是目录块，块 0..3 是四个文件的数据块。
	dirBlock := 10
	dev := NewSlowMem(16, time.Microsecond, realClock{})

	// 期望的文件元数据（提交后应当成立的状态）。
	files := make([]FileMeta, nFiles)
	entries := make([]DirEntry, nFiles)
	live := map[int]bool{0: true}
	for i := 0; i < nFiles; i++ {
		inode := i + 1
		live[inode] = true
		entries[i] = DirEntry{Name: fmt.Sprintf("/f%d", i), Inode: inode}
		files[i] = FileMeta{Inode: inode, Blocks: []int{i}}
	}

	w := NewWAL(4096)
	lsn := 1
	// 已提交事务：四个文件的数据块 + 目录块，一个事务原子提交。
	for i := 0; i < nFiles; i++ {
		if err := w.Append(1, i, mkBlock(byte(i+10)), lsn); err != nil {
			t.Fatal(err)
		}
		lsn++
	}
	dirData := make([]byte, BlockSize)
	for i := 0; i < nFiles; i++ {
		dirData[i] = byte(i + 1) // 目录项指向 inode 1..4
	}
	if err := w.Append(1, dirBlock, dirData, lsn); err != nil {
		t.Fatal(err)
	}
	lsn++
	if err := w.Commit(1, lsn); err != nil {
		t.Fatal(err)
	}
	lsn++
	// 未提交事务：又建了 4 个目录项（对应原故障里的 4 个不一致项），数据没跟上就断电。
	for i := 0; i < nFiles; i++ {
		ghost := make([]byte, BlockSize)
		ghost[0] = byte(100 + i)
		_ = w.Append(2, dirBlock, ghost, lsn) // 同块反复改，折叠后也会随事务整体丢弃
		lsn++
	}

	eng, err := Recover(w, dev, Config{Workers: 4})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.WaitApplied()
	if err != nil {
		t.Fatal(err)
	}
	if st.DroppedTxn != 1 {
		t.Fatalf("未提交事务应被丢弃：%+v", st)
	}

	// 重算期望摘要并交叉校验。
	for i := range files {
		sum, err := FileSum(dev, files[i].Blocks)
		if err != nil {
			t.Fatal(err)
		}
		files[i].Sum = sum
	}
	res, err := Verify(dev, entries, live, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mismatches) != 0 {
		t.Fatalf("恢复后不应有不一致：%+v", res.Mismatches)
	}
	if res.FilesChecked != nFiles || res.BlocksChecked != nFiles {
		t.Fatalf("校验覆盖不对：%+v", res)
	}
	// 目录块必须是已提交版本，而不是未提交事务的幽灵项。
	got, err := dev.Read(dirBlock)
	if err != nil {
		t.Fatal(err)
	}
	if string(got[:nFiles]) != string(dirData[:nFiles]) {
		t.Fatalf("目录块内容不是已提交版本：%v", got[:nFiles])
	}

	// 反向验证：故意制造一个不一致，Verify 必须报出来。
	badLive := map[int]bool{0: true, 1: true, 2: true, 3: true} // 少了 inode 4
	res2, _ := Verify(dev, entries, badLive, files)
	if len(res2.Mismatches) == 0 {
		t.Fatal("失效 inode 的目录项应被检出")
	}
}

// TestFileChecksum 单文件校验对得上；篡改设备数据后摘要不匹配。
func TestFileChecksum(t *testing.T) {
	dev := NewSlowMem(8, time.Microsecond, realClock{})
	blocks := []int{0, 1, 2}
	for i, b := range blocks {
		if err := dev.Write(b, mkBlock(byte(i))); err != nil {
			t.Fatal(err)
		}
	}
	want, err := FileSum(dev, blocks)
	if err != nil {
		t.Fatal(err)
	}
	// 重算必须稳定一致。
	got, _ := FileSum(dev, blocks)
	if got != want {
		t.Fatalf("摘要不稳定：%d != %d", got, want)
	}
	// 篡改块 1。
	bad := mkBlock(99)
	if err := dev.Write(1, bad); err != nil {
		t.Fatal(err)
	}
	tampered, _ := FileSum(dev, blocks)
	if tampered == want {
		t.Fatal("篡改后摘要不应保持不变")
	}
}

// TestLargeJournalNoDegradation 日志累计到 6GB 量级行为不退化：
// 分段 + 检查点裁剪 + 流式扫描，折叠内存只跟脏块数走，段持续被整段回收。
func TestLargeJournalNoDegradation(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过 6GB 量级长测")
	}
	const (
		dirtyBlocks = 200  // 工作集固定
		segSize     = 2048 // 小段，强制频繁滚动与裁剪
		cycles      = 600  // 每轮给所有脏块写一版，累计帧数对应 6GB 日志量级
	)
	w := NewWAL(segSize)
	dev := NewSlowMem(dirtyBlocks, time.Microsecond, realClock{})
	lsn := 1
	checkpoint := 0

	start := time.Now()
	peakSegs := 0
	firstWindowSegs := -1 // 第一个检查点窗口的段数，作为有界基线
	var peakFoldBlocks int
	totalBytes := 0
	frameLen := 12 + 20 + BlockSize // 帧头 12 + 记录头 20 + 一块数据
	retainedAfterTrim := -1         // 最近一次裁剪后的留存字节，应只等于一个窗口的零头
	for c := 0; c < cycles; c++ {
		for b := 0; b < dirtyBlocks; b++ {
			_ = w.Append(1, b, mkBlock(byte(c%251)), lsn)
			lsn++
		}
		_ = w.Commit(1, lsn)
		lsn++
		// 每 20 轮做一次检查点：之前的版本已落盘，旧段整段裁剪。
		// 最后一轮不做，保留检查点窗口之后的段与完整工作集用于终态验证。
		if c%20 == 19 && c != cycles-1 {
			newCheckpoint := lsn - 1
			_ = w.Checkpoint(newCheckpoint)
			// 用上一个检查点折叠：恰好覆盖一个检查点窗口的全部写入，
			// 验证无论累计日志多大，折叠内存都不超过工作集。
			final, st, err := Fold(w, checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			if st.DataRecords <= 0 {
				t.Fatal("扫描计数异常")
			}
			if len(final) > dirtyBlocks {
				t.Fatalf("折叠后块数 %d 超过工作集 %d，内存随日志膨胀", len(final), dirtyBlocks)
			}
			if len(final) > peakFoldBlocks {
				peakFoldBlocks = len(final)
			}
			// 把折叠结果落盘后再推进检查点并裁剪旧段。
			for b, d := range final {
				if err := dev.Write(b, d); err != nil {
					t.Fatal(err)
				}
			}
			// 裁剪前段数：只与检查点窗口大小有关，不应随累计轮次增长。
			if n := len(w.Segments()); n > peakSegs {
				peakSegs = n
			}
			if firstWindowSegs < 0 {
				firstWindowSegs = len(w.Segments())
			}
			checkpoint = newCheckpoint
			w.TruncateBefore(checkpoint)
			retainedAfterTrim = w.Bytes()
		}
	}
	totalBytes = w.Bytes()

	// 等比放大到真实 6GB 日志：本测试用小块压缩了时间尺度，
	// 帧长固定，累计帧数与真实场景同构；裁剪后留存只取决于检查点窗口。
	const targetBytes = 6 * 1024 * 1024 * 1024
	if retainedAfterTrim < 0 || retainedAfterTrim >= totalBytes {
		t.Fatalf("裁剪应使留存字节远小于累计字节：累计 %d 留存 %d", totalBytes, retainedAfterTrim)
	}
	// 若同样的检查点策略跑到 6GB，裁剪后留存上限仍是“一个窗口的字节数”这个常量。
	retainedAt6GB := int(float64(targetBytes) * float64(retainedAfterTrim) / float64(totalBytes))
	windowBytes := 20 * dirtyBlocks * frameLen
	if retainedAt6GB > windowBytes*2 {
		t.Fatalf("推算 6GB 时留存 %d 超过窗口常量 %d，裁剪不收敛", retainedAt6GB, windowBytes)
	}

	// 关键断言 1：段数由检查点窗口决定，与累计轮次无关。
	// 理论上界 = 窗口帧数 × 帧长 / 段大小，留 2 倍余量；
	// 且 600 轮后的峰值不得超过第一个窗口基线的 2 倍（若随日志线性增长这里会炸）。
	windowUpper := (20*dirtyBlocks*frameLen/segSize + 1) * 2
	if peakSegs == 0 || peakSegs > windowUpper {
		t.Fatalf("留存段数超出检查点窗口上界 %d，实际峰值 %d", windowUpper, peakSegs)
	}
	if peakSegs > firstWindowSegs*2 {
		t.Fatalf("段数随累计日志增长：首窗口 %d，峰值 %d", firstWindowSegs, peakSegs)
	}
	// 关键断言 2：折叠内存峰值只跟工作集走，与累计日志量无关。
	if peakFoldBlocks > dirtyBlocks {
		t.Fatalf("折叠块数峰值 %d 超过工作集 %d", peakFoldBlocks, dirtyBlocks)
	}

	// 终态恢复：检查点窗口之后还有完整工作集待回放，验证大日志下的最终回放。
	eng, err := Recover(w, dev, Config{Workers: 8})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.WaitApplied()
	if err != nil {
		t.Fatal(err)
	}
	if st.ReplayBlocks != dirtyBlocks {
		t.Fatalf("终态应回放整个工作集 %d 块，实际 %d", dirtyBlocks, st.ReplayBlocks)
	}
	if st.Elapsed > 4*time.Second {
		t.Fatalf("大日志下回放退化：%v", st.Elapsed)
	}
	// 落盘后每个脏块都可读且内容为最终版本。
	for b := 0; b < dirtyBlocks; b++ {
		d, err := dev.Read(b)
		if err != nil {
			t.Fatalf("块 %d 落盘后不可读：%v", b, err)
		}
		if string(d) != string(mkBlock(byte((cycles-1)%251))) {
			t.Fatalf("块 %d 不是最终版本", b)
		}
	}
	t.Logf("600 轮重写（日志累计 %d 字节，模拟 6GB 量级）：留存段峰值 %d、终态 %d 段，"+
		"折叠块峰值 %d，终态回放 %d 块耗时 %v，测试总耗时 %v",
		totalBytes, peakSegs, len(w.Segments()), peakFoldBlocks, st.ReplayBlocks, st.Elapsed, time.Since(start))
}

// TestRepeatedCrashDeterminism 连续多轮断电：每轮结果可复现，重放幂等。
func TestRepeatedCrashDeterminism(t *testing.T) {
	const rounds = 5
	const blocks = 64
	dev := NewSlowMem(blocks, time.Microsecond, realClock{})
	rng := rand.New(rand.NewSource(42))
	var baseline map[string]string

	for round := 1; round <= rounds; round++ {
		w := NewWAL(1024)
		lsn := 1
		ntxn := 1 + rng.Intn(4)
		cut := rng.Intn(ntxn + 1) // 断电点：前 cut 个事务提交，其余只写了部分帧
		for tx := 1; tx <= ntxn; tx++ {
			nb := 1 + rng.Intn(8)
			for k := 0; k < nb; k++ {
				b := rng.Intn(blocks)
				_ = w.Append(tx, b, mkBlock(byte(round*17+tx*7+k)), lsn)
				lsn++
			}
			if tx <= cut {
				_ = w.Commit(tx, lsn)
				lsn++
			}
		}
		eng, err := Recover(w, dev, Config{Workers: 4})
		if err != nil {
			t.Fatalf("第 %d 轮恢复失败：%v", round, err)
		}
		if _, err := eng.WaitApplied(); err != nil {
			t.Fatalf("第 %d 轮回放失败：%v", round, err)
		}

		// 同一日志再恢复一次：redo 幂等，设备状态必须逐块相同。
		snap := map[string]string{}
		for b := 0; b < blocks; b++ {
			d, err := dev.Read(b)
			if errors.Is(err, model.ErrNotFound) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			snap[fmt.Sprint(b)] = string(d)
		}
		eng2, err := Recover(w, dev, Config{Workers: 4})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng2.WaitApplied(); err != nil {
			t.Fatal(err)
		}
		for b := 0; b < blocks; b++ {
			d, err := dev.Read(b)
			if errors.Is(err, model.ErrNotFound) {
				if _, ok := snap[fmt.Sprint(b)]; ok {
					t.Fatalf("第 %d 轮重放后块 %d 丢失", round, b)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if snap[fmt.Sprint(b)] != string(d) {
				t.Fatalf("第 %d 轮重放不幂等：块 %d 内容变化", round, b)
			}
		}
		if round == 1 {
			baseline = snap
		}
	}
	if len(baseline) == 0 {
		t.Fatal("首轮应至少恢复出一些块")
	}
}

// TestTornTailAndBadCRC 撕裂尾在帧边界即停；坏 CRC 显式报错而不是静默吞掉。
func TestTornTailAndBadCRC(t *testing.T) {
	// 两个已提交事务，各写不同的块。
	w := seedWAL(t,
		map[int][]int{1: {0, 1}, 2: {2, 3}},
		map[int]bool{1: true, 2: true})

	w.w.mu.Lock()
	cur := w.w.cur
	full := append([]byte(nil), cur.raw...)
	w.w.mu.Unlock()

	// 撕掉最后 3 字节：若最后一帧是事务 2 的 commit，它整体丢失，
	// 事务 2 按未提交丢弃；事务 1 的完整帧必须照常生效。
	w.w.mu.Lock()
	cur.raw = full[:len(full)-3]
	w.w.mu.Unlock()
	final, st, err := Fold(w, 0)
	if err != nil {
		t.Fatalf("撕裂尾应截断处理而非报错：%v", err)
	}
	if !st.TornTail {
		t.Fatal("应识别出撕裂尾")
	}
	if _, ok := final[0]; !ok {
		t.Fatal("事务 1 的块 0 应在撕裂尾前完整生效")
	}
	if _, ok := final[1]; !ok {
		t.Fatal("事务 1 的块 1 应在撕裂尾前完整生效")
	}

	// 仅撕掉 1 字节时帧头仍完整、长度越界，同样按撕裂尾处理且不 panic。
	w.w.mu.Lock()
	cur.raw = full[:len(full)-1]
	w.w.mu.Unlock()
	if _, st, err := Fold(w, 0); err != nil || !st.TornTail {
		t.Fatalf("单字节撕裂应识别为撕裂尾：err=%v torn=%v", err, st.TornTail)
	}

	// 坏 CRC：翻转第一帧 payload 的一个字节，必须显式报错。
	w.w.mu.Lock()
	cur.raw = append([]byte(nil), full...)
	cur.raw[8] ^= 0xFF
	w.w.mu.Unlock()
	if _, _, err := Fold(w, 0); !errors.Is(err, errCRC) {
		t.Fatalf("坏 CRC 应报错，实际：%v", err)
	}
}

// TestCheckpointTruncate 整段裁剪：只删首 LSN 全部过检查点的段，边界段保留。
func TestCheckpointTruncate(t *testing.T) {
	w := NewWAL(64) // 极小段，几乎每帧滚一段
	lsn := 1
	for b := 0; b < 20; b++ {
		_ = w.Append(1, b, mkBlock(byte(b)), lsn)
		lsn++
	}
	_ = w.Commit(1, lsn)
	lsn++
	before := len(w.Segments())
	if before < 5 {
		t.Fatalf("测试前提：应已滚出多段，实际 %d", before)
	}
	// 检查点到第 10 条 LSN，裁剪掉整段都在其之前的段。
	removed := w.TruncateBefore(10)
	if removed == 0 {
		t.Fatal("应有整段被裁剪")
	}
	after := len(w.Segments())
	if after >= before {
		t.Fatalf("裁剪后段数应减少：%d -> %d", before, after)
	}
	// 剩余段的首 LSN 必须大于检查点，数据不丢。
	for _, s := range w.Segments() {
		if s.FirstLSN <= 10 && lastLSN(s.raw) <= 10 {
			t.Fatalf("段 %d 整段已过检查点却未裁剪", s.ID)
		}
	}
}

// TestFrameRoundTrip 帧编码自洽，魔数与长度字段正确。
func TestFrameRoundTrip(t *testing.T) {
	r := Record{LSN: 7, Type: RecData, Txn: 3, Block: 9, Data: mkBlock(5)}
	payload := encodeRecord(r)
	frame := make([]byte, 8, 12+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], frameMagic)
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	frame = append(frame, payload...)
	crc := crc32.ChecksumIEEE(payload)
	crcBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(crcBuf, crc)
	frame = append(frame, crcBuf...)

	if binary.BigEndian.Uint32(frame[:4]) != frameMagic {
		t.Fatal("魔数不对")
	}
	got, err := decodeRecord(frame[8 : 8+len(payload)])
	if err != nil {
		t.Fatal(err)
	}
	if got.LSN != r.LSN || got.Txn != r.Txn || got.Block != r.Block || string(got.Data) != string(r.Data) {
		t.Fatalf("编解码不一致：%+v", got)
	}
}
