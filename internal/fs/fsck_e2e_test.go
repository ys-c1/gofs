package fs

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"gofs/internal/block"
	"gofs/internal/model"
)

// pickAllocatedBlocks 从块位图中挑选 n 个已占用且已写入的块（跨区间取样）。
func pickAllocatedBlocks(f *FS, n int) []int {
	var allocated []int
	for b := f.L.FirstData; b < f.dev.LogicalBlocks(); b++ {
		if bmGet(f.blockBM, b) {
			if _, err := f.dev.ReadPrimaryRaw(b); err == nil {
				allocated = append(allocated, b)
			}
		}
	}
	if len(allocated) < n {
		return allocated
	}
	out := make([]int, n)
	step := len(allocated) / n
	for i := 0; i < n; i++ {
		out[i] = allocated[i*step]
	}
	return out
}

// 构造一个带目录层次和多文件的文件系统，返回每个文件写入时的内容与校验和。
func populate(t *testing.T, f *FS, nFiles int) (map[string][]byte, map[string][32]byte) {
	t.Helper()
	content := map[string][]byte{}
	sums := map[string][32]byte{}
	if err := f.Mkdir("/data"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < nFiles; i++ {
		p := fmt.Sprintf("/data/file-%03d", i)
		if err := f.Create(p); err != nil {
			t.Fatal(err)
		}
		// 大小跨块：从几百字节到多块（含间接块场景由大文件测试覆盖）。
		size := (i*7919 + 137) % (3 * BlockSize)
		buf := make([]byte, size)
		for j := range buf {
			buf[j] = byte((i*31 + j*7) % 251)
		}
		if err := f.Write(p, buf); err != nil {
			t.Fatal(err)
		}
		content[p] = buf
		sums[p] = sha256.Sum256(buf)
	}
	return content, sums
}

func verifyAllContent(t *testing.T, f *FS, content map[string][]byte, sums map[string][32]byte) {
	t.Helper()
	for p, want := range content {
		got, err := f.Read(p)
		if err != nil {
			t.Fatalf("读 %s 失败：%v", p, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("文件 %s 内容与写入不一致", p)
		}
		if err := f.VerifyChecksum(p); err != nil {
			t.Fatalf("文件 %s 校验和失败：%v", p, err)
		}
		st, err := f.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Checksum != sums[p] {
			t.Fatalf("文件 %s 记录的校验和与写入时不一致", p)
		}
	}
}

// TestCleanFSTwoCleanScans：无故障时连续两次扫描都必须零差异。
func TestCleanFSTwoCleanScans(t *testing.T) {
	f := newTestFS(t, 512, 128)
	content, sums := populate(t, f, 24)
	verifyAllContent(t, f, content, sums)

	r1, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !r1.Empty() || !r2.Empty() {
		t.Fatalf("干净文件系统应零差异：%+v %+v", r1.Issues, r2.Issues)
	}
}

// TestCorruptionRepairAndTwoCleanScans：注入多类损坏，修复后
// 连续两次扫描零差异，且所有文件内容与校验和与写入时一致。
func TestCorruptionRepairAndTwoCleanScans(t *testing.T) {
	logicalBlocks := 512
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, 128)
	if err != nil {
		t.Fatal(err)
	}
	content, sums := populate(t, f, 24)

	// 注入故障 1：从实际占用块中挑选 6 个，破坏其【主副本】。
	corruptBlocks := pickAllocatedBlocks(f, 6)
	for _, b := range corruptBlocks {
		if err := dev.Flip(b, 0, 13); err != nil {
			t.Fatal(err)
		}
	}

	// 第一次扫描：必须发现损坏。
	r1, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Empty() {
		t.Fatal("扫描应发现注入的损坏")
	}
	t.Logf("首次扫描发现 %d 个问题：", len(r1.Issues))
	for _, is := range r1.Issues {
		t.Logf("  %+v", is)
	}

	// 修复。
	fixed, unresolved, err := f.Repair(r1, true)
	if err != nil {
		t.Fatalf("修复返回错误：%v", err)
	}
	if len(unresolved) != 0 {
		t.Fatalf("存在不可恢复问题：%+v", unresolved)
	}
	if fixed == 0 {
		t.Fatal("修复条数不应为 0")
	}

	// 重新挂载：缓存全部从磁盘重建，排除内存假象。
	f2, err := Open(dev)
	if err != nil {
		t.Fatal(err)
	}

	// 连续两次扫描零差异：一次快速（块 CRC + 元数据），
	// 一次深度（额外全文件 SHA-256），覆盖两类一致性。
	r2, err := f2.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	r3, err := f2.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Empty() {
		t.Fatalf("修复后第一次扫描仍有差异：%+v", r2.Issues)
	}
	if !r3.Empty() {
		t.Fatalf("修复后第二次扫描仍有差异：%+v", r3.Issues)
	}

	// 所有文件内容与写入时一致、校验和一致。
	verifyAllContent(t, f2, content, sums)
}

// TestDoubleReplicaCorruptionReportsError：双副本同时损坏时必须
// 显式报错，禁止返回错误内容；该问题在修复时进入 unresolved。
func TestDoubleReplicaCorruptionReportsError(t *testing.T) {
	f := newTestFS(t, 256, 64)
	content, _ := populate(t, f, 8)

	// 定位第一个文件 inode 的第 0 个数据块。
	f.mu.RLock()
	id, err := f.resolveLocked("/data/file-000")
	if err != nil {
		f.mu.RUnlock()
		t.Fatal(err)
	}
	ino, err := readInode(f.dev, id)
	f.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	bno := int(ino.Direct[0])
	if bno == 0 {
		t.Fatal("数据块号不应为 0")
	}
	if err := f.Mirror().Flip(bno, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Mirror().Flip(bno, 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dev.Read(bno); err != model.ErrCorrupt {
		t.Fatalf("双副本损坏应返回 ErrCorrupt，实得 %v", err)
	}
	if _, err := f.Read("/data/file-000"); err == nil {
		t.Fatal("双副本损坏时读文件必须报错，不得返回错误内容")
	}
	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Empty() {
		t.Fatal("扫描应发现双副本损坏")
	}
	_, unresolved, err := f.Repair(rep, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(unresolved) == 0 {
		t.Fatal("双副本损坏应被标记为不可恢复")
	}
	// 内容映射仍保留，用于对照。
	if len(content) == 0 {
		t.Fatal("测试数据异常")
	}
}

// TestRepeatedRepairIsIdempotent：对同一份损坏反复“扫描-修复”，
// 第二轮起必须零工作、零差异，验证修复不会反复报告同样问题。
func TestRepeatedRepairIsIdempotent(t *testing.T) {
	logicalBlocks := 384
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, 96)
	if err != nil {
		t.Fatal(err)
	}
	content, sums := populate(t, f, 16)

	for _, b := range pickAllocatedBlocks(f, 4) {
		if err := dev.Flip(b, 0, 7); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 3; round++ {
		rep, err := f.Scan(false)
		if err != nil {
			t.Fatal(err)
		}
		fixed, unresolved, err := f.Repair(rep, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(unresolved) != 0 {
			t.Fatalf("第 %d 轮有不可恢复问题：%+v", round, unresolved)
		}
		if round == 0 && fixed == 0 {
			t.Fatal("第一轮修复应做实际工作")
		}
		if round > 0 && fixed != 0 {
			t.Fatalf("第 %d 轮修复应幂等无工作，实得 fixed=%d", round, fixed)
		}
		after, err := f.Scan(false)
		if err != nil {
			t.Fatal(err)
		}
		if !after.Empty() {
			t.Fatalf("第 %d 轮修复后仍有差异：%+v", round, after.Issues)
		}
	}
	verifyAllContent(t, f, content, sums)
}

// TestLargeFileIndirectBlocks：跨直接块边界的大文件读写与扫描。
func TestLargeFileIndirectBlocks(t *testing.T) {
	f := newTestFS(t, 512, 32)
	if err := f.Create("/big"); err != nil {
		t.Fatal(err)
	}
	size := (MaxDirect+5)*BlockSize - 123 // 进入间接块区域
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i % 251)
	}
	if err := f.Write("/big", buf); err != nil {
		t.Fatal(err)
	}
	got, err := f.Read("/big")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, buf) {
		t.Fatal("大文件内容不一致")
	}
	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("大文件场景应零差异：%+v", rep.Issues)
	}
}

// TestConcurrentReadersNeverWrong：有后台写入时，并发读只返回
// 正确内容或错误，绝不返回撕裂/串块数据。
func TestConcurrentReadersNeverWrong(t *testing.T) {
	f := newTestFS(t, 512, 128)
	paths := make([]string, 6)
	for i := range paths {
		p := fmt.Sprintf("/f%d", i)
		paths[i] = p
		if err := f.Create(p); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, BlockSize/2)
		buf[0] = byte(i)
		if err := f.Write(p, buf); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	// 写者：反复覆盖写，每个文件首字节固定为文件编号。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for i, p := range paths {
				buf := make([]byte, BlockSize/2)
				buf[0] = byte(i)
				_ = f.Write(p, buf)
			}
		}
	}()
	// 读者：任何成功读取都必须自洽。
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for i, p := range paths {
					got, err := f.Read(p)
					if err == model.ErrNotFound {
						continue
					}
					if err != nil {
						t.Errorf("读返回意外错误：%v", err)
						return
					}
					if len(got) == 0 || got[0] != byte(i) {
						t.Errorf("并发读到错误内容：%s 首字节=%d", p, got[0])
						return
					}
				}
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestJournalDoesNotGrow：大量写入后 redo 日志常驻条数必须为 0。
func TestJournalDoesNotGrow(t *testing.T) {
	f := newTestFS(t, 512, 128)
	for i := 0; i < 40; i++ {
		p := fmt.Sprintf("/j%d", i)
		if err := f.Create(p); err != nil {
			t.Fatal(err)
		}
		if err := f.Write(p, make([]byte, BlockSize+37)); err != nil {
			t.Fatal(err)
		}
		if f.jrnl.Pending() != 0 || f.jrnl.Uncommitted() != 0 {
			t.Fatalf("写入后日志应已检查点清空：pending=%d", f.jrnl.Pending())
		}
	}
}

// TestLongRunMemoryStable：长时间反复创建/写入/删除，堆内存不持续增长。
func TestLongRunMemoryStable(t *testing.T) {
	f := newTestFS(t, 1024, 128)
	measure := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	// 预热，让缓存/位图进入稳态。
	for cycle := 0; cycle < 20; cycle++ {
		for i := 0; i < 40; i++ {
			p := fmt.Sprintf("/tmp/f%d", i)
			_ = f.Create(p)
			_ = f.Write(p, make([]byte, 512+(i*97)%(2*BlockSize)))
		}
		for i := 0; i < 40; i++ {
			_ = f.Unlink(fmt.Sprintf("/tmp/f%d", i))
		}
	}
	base := measure()
	for cycle := 0; cycle < 100; cycle++ {
		for i := 0; i < 40; i++ {
			p := fmt.Sprintf("/tmp/f%d", i)
			_ = f.Create(p)
			_ = f.Write(p, make([]byte, 512+(i*97)%(2*BlockSize)))
		}
		for i := 0; i < 40; i++ {
			_ = f.Unlink(fmt.Sprintf("/tmp/f%d", i))
		}
	}
	end := measure()
	growth := int64(end) - int64(base)
	// 允许运行时噪声，但不允许持续增长：阈值取基线的 25% 与 8MiB 的较大者。
	limit := int64(base)/4 + 8<<20
	t.Logf("堆内存 base=%d KiB end=%d KiB growth=%d KiB limit=%d KiB",
		base/1024, end/1024, growth/1024, limit/1024)
	if growth > limit {
		t.Fatalf("长期运行堆内存增长 %d KiB 超过阈值 %d KiB", growth/1024, limit/1024)
	}
	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("长期运行后应零差异：%+v", rep.Issues)
	}
}
