package fs

import (
	"runtime"
	"testing"
	"time"

	"gofs/internal/block"
)

// baselineSequentialReadIO 顺序读取全部逻辑块主副本一遍，返回读取次数与耗时。
func baselineSequentialReadIO(dev blockDevice) (int, time.Duration) {
	start := time.Now()
	n := 0
	for b := 0; b < dev.LogicalBlocks(); b++ {
		_, _ = dev.ReadPrimaryRaw(b)
		n++
	}
	return n, time.Since(start)
}

// buildPerfFS 构造一个数据块占用较高的文件系统用于性能/内存测量。
func buildPerfFS(t *testing.T, logicalBlocks, inodes, nFiles int) (*FS, *block.Mirror) {
	t.Helper()
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, inodes)
	if err != nil {
		t.Fatal(err)
	}
	populate(t, f, nFiles)
	return f, dev
}

// TestFsckIOBudgetWithin15x：快速扫描的逻辑读次数不得超过全盘顺序读的 1.5 倍。
// 这是与介质无关的硬性 I/O 预算：快速路径每个逻辑块恰好读一次，
// 额外只产生少量元数据块读取（位图/inode 表/目录块本身也在那一遍里）。
func TestFsckIOBudgetWithin15x(t *testing.T) {
	const logicalBlocks = 2048
	f, dev := buildPerfFS(t, logicalBlocks, 512, 60)

	counted := &countedDevice{inner: dev}
	_, _ = baselineSequentialReadIO(counted)
	baseCount := counted.reads.Load()
	if baseCount != int64(logicalBlocks) {
		t.Fatalf("基准应读 %d 块，实得 %d", logicalBlocks, baseCount)
	}

	f.dev = counted // 让扫描经过计数包装器
	counted.reads.Store(0)
	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("干净文件系统应零差异：%+v", rep.Issues)
	}
	scanReads := counted.reads.Load()
	budget := int64(float64(baseCount) * 1.5)
	ratio := float64(scanReads) / float64(baseCount)
	t.Logf("顺序读 I/O=%d  快速扫描 I/O=%d  预算(1.5x)=%d  比例=%.2f",
		baseCount, scanReads, budget, ratio)
	if scanReads > budget {
		t.Fatalf("扫描 I/O %d 超过顺序读 1.5 倍预算 %d", scanReads, budget)
	}
	f.dev = dev
}

// TestFsckWallClockWithin15x：在带固定读延迟的模拟设备上，
// 墙钟耗时同样不得超过全盘顺序读的 1.5 倍（I/O 主导场景）。
func TestFsckWallClockWithin15x(t *testing.T) {
	if raceEnabled {
		t.Skip("race 检测的插桩开销会扭曲墙钟比例，改由 I/O 预算测试保证")
	}
	const logicalBlocks = 1024
	f, dev := buildPerfFS(t, logicalBlocks, 256, 30)

	// 较大的固定读延迟让墙钟由块访问次数主导，CPU/调度开销可忽略；
	// 基准与扫描各取 5 轮最小值降噪。
	slow := &slowDevice{inner: dev, latency: 5 * time.Microsecond}
	var baseTime time.Duration
	for i := 0; i < 3; i++ {
		_, d := baselineSequentialReadIO(slow)
		if baseTime == 0 || d < baseTime {
			baseTime = d
		}
	}

	var scanTime time.Duration
	for i := 0; i < 3; i++ {
		f.dev = slow
		start := time.Now()
		rep, err := f.Scan(false)
		d := time.Since(start)
		f.dev = dev
		if err != nil {
			t.Fatal(err)
		}
		if !rep.Empty() {
			t.Fatalf("干净文件系统应零差异：%+v", rep.Issues)
		}
		if scanTime == 0 || d < scanTime {
			scanTime = d
		}
	}
	limit := time.Duration(float64(baseTime) * 1.5)
	ratio := float64(scanTime) / float64(baseTime)
	t.Logf("模拟设备：顺序读=%v  扫描=%v  1.5倍上限=%v  比例=%.2f",
		baseTime, scanTime, limit, ratio)
	if scanTime > limit {
		t.Fatalf("扫描墙钟 %v 超过顺序读 1.5 倍上限 %v", scanTime, limit)
	}
}

// TestDeepVerifyIsExplicit：深度校验（SHA-256 重读）是显式选项，
// 其 I/O 约为快速扫描的两倍；快速扫描默认不做第二遍数据读。
func TestDeepVerifyIsExplicit(t *testing.T) {
	const logicalBlocks = 1024
	f, dev := buildPerfFS(t, logicalBlocks, 256, 30)

	counted := &countedDevice{inner: dev}
	f.dev = counted
	if _, err := f.Scan(false); err != nil {
		t.Fatal(err)
	}
	fastReads := counted.reads.Load()

	counted.reads.Store(0)
	rep, err := f.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("应零差异：%+v", rep.Issues)
	}
	deepReads := counted.reads.Load()
	t.Logf("快速扫描 I/O=%d  深度校验 I/O=%d", fastReads, deepReads)
	if deepReads <= fastReads {
		t.Fatal("深度校验应产生额外的数据重读 I/O")
	}
	f.dev = dev
}

// TestDeepVerifyDetectsSilentCorruption：注入“CRC 自洽但内容被篡改”
// 的静默损坏——快速扫描（只看块 CRC）发现不了，深度校验（SHA-256）必须发现。
func TestDeepVerifyDetectsSilentCorruption(t *testing.T) {
	const logicalBlocks = 1024
	f, _ := buildPerfFS(t, logicalBlocks, 256, 30)

	// 取一个文件的第一个数据块，读出后篡改内容并以合法 CRC 写回两个副本。
	f.mu.RLock()
	id, err := f.resolveLocked("/data/file-001")
	if err != nil {
		f.mu.RUnlock()
		t.Fatal(err)
	}
	ino, err := readInode(f.mirror, id)
	f.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	bno := int(ino.Direct[0])
	if bno == 0 {
		t.Fatal("数据块号不应为 0")
	}
	raw, err := f.mirror.Read(bno)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 0x5a
	if err := f.mirror.OverwriteBoth(bno, raw); err != nil {
		t.Fatal(err)
	}

	fast, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !fast.Empty() {
		t.Fatalf("静默损坏不应被块级 CRC 扫描发现：%+v", fast.Issues)
	}
	deep, err := f.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	if deep.count(kindChecksumMismatch) == 0 {
		t.Fatal("深度校验应发现 SHA-256 不一致")
	}
	// 普通读路径受镜像 CRC 保护，会正常返回被篡改内容，
	// 因此端到端校验和是最后防线，VerifyChecksum 也必须报错。
	if err := f.VerifyChecksum("/data/file-001"); err == nil {
		t.Fatal("VerifyChecksum 应报告内容损坏")
	}
}

// TestSilentCorruptionRepairCycle：静默损坏经深度扫描发现后，
// 镜像恢复修复，修复后深度扫描零差异、内容与写入一致。
func TestSilentCorruptionRepairCycle(t *testing.T) {
	const logicalBlocks = 1024
	f, _ := buildPerfFS(t, logicalBlocks, 256, 30)
	want, ok := contentOf(t, f, "/data/file-002")
	if !ok {
		t.Fatal("测试数据缺失")
	}

	f.mu.RLock()
	id, err := f.resolveLocked("/data/file-002")
	if err != nil {
		f.mu.RUnlock()
		t.Fatal(err)
	}
	ino, err := readInode(f.mirror, id)
	f.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	bno := int(ino.Direct[0])
	raw, err := f.mirror.Read(bno)
	if err != nil {
		t.Fatal(err)
	}
	raw[1] ^= 0xa5
	if err := f.mirror.OverwriteBoth(bno, raw); err != nil {
		t.Fatal(err)
	}

	rep, err := f.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.count(kindChecksumMismatch) == 0 {
		t.Fatal("深度扫描应发现校验和不一致")
	}
	// 双副本都被篡改时，修复应明确报告不可恢复而不是假装成功。
	_, unresolved, err := f.Repair(rep, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(unresolved) == 0 {
		t.Fatal("双副本静默损坏无法从镜像恢复，必须列入 unresolved")
	}
	// 模拟从备份把【镜像副本】恢复为正确内容；随后修复即可用镜像自愈主副本。
	good := make([]byte, BlockSize)
	copy(good, want[:len(want)])
	physBackup := f.Mirror().LogicalBlocks() + bno
	if err := f.Mirror().Raw().WriteAt(physBackup, good); err != nil {
		t.Fatal(err)
	}
	rep2, err := f.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	_, unresolved2, err := f.Repair(rep2, true)
	if err != nil || len(unresolved2) != 0 {
		t.Fatalf("备份恢复后修复应成功：%+v %v", unresolved2, err)
	}
	r3, err := f.Scan(true)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Empty() {
		t.Fatalf("修复后深度扫描应零差异：%+v", r3.Issues)
	}
	// 最终读出内容必须与写入时完全一致。
	got, err := f.Read("/data/file-002")
	if err != nil || string(got) != string(want) {
		t.Fatalf("修复后内容不一致：len=%d err=%v", len(got), err)
	}
}

func contentOf(t *testing.T, f *FS, p string) ([]byte, bool) {
	t.Helper()
	got, err := f.Read(p)
	if err != nil {
		return nil, false
	}
	return got, true
}

// TestFsckResidentMemoryUnder800MB：扫描的常驻堆内存与设备容量解耦——
// 扫描不缓存任何数据块，只保留位图与 inode 级元数据。
func TestFsckResidentMemoryUnder800MB(t *testing.T) {
	if testing.Short() {
		t.Skip("内存测试在 -short 下跳过")
	}
	const logicalBlocks = 2048
	f, _ := buildPerfFS(t, logicalBlocks, 512, 60)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("应零差异：%+v", rep.Issues)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	const limit uint64 = 800 << 20
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("扫描前后 HeapAlloc: before=%d MiB after=%d MiB delta=%d MiB",
		before.HeapAlloc>>20, after.HeapAlloc>>20, delta>>20)
	if after.HeapAlloc > limit {
		t.Fatalf("常驻堆内存 %d MiB 超过 800MiB 上限", after.HeapAlloc>>20)
	}
	if delta > int64(64<<20) {
		t.Fatalf("扫描引入的堆增量 %d MiB 异常偏大（疑似缓存了数据块）", delta>>20)
	}
	// 再跑一轮确认内存不随扫描次数累积。
	runtime.GC()
	var before2 runtime.MemStats
	runtime.ReadMemStats(&before2)
	if _, err := f.Scan(false); err != nil {
		t.Fatal(err)
	}
	var after2 runtime.MemStats
	runtime.ReadMemStats(&after2)
	growth2 := int64(after2.HeapAlloc) - int64(before2.HeapAlloc)
	if growth2 > int64(16<<20) {
		t.Fatalf("重复扫描堆增长 %d MiB，存在累积分配", growth2>>20)
	}
}
