package audit

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func percentileNS(sorted []int64, q float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * q)
	return sorted[idx]
}

func sortDurations(ns []int64) (p50, p95, p99, max time.Duration) {
	sort.Slice(ns, func(i, j int) bool { return ns[i] < ns[j] })
	return time.Duration(percentileNS(ns, 0.50)),
		time.Duration(percentileNS(ns, 0.95)),
		time.Duration(percentileNS(ns, 0.99)),
		time.Duration(ns[len(ns)-1])
}

// TestFileReopenTraceAndContinue 验证关闭重开后全部记录可回溯，
// 且序号水位接续，跨多次打开仍然 1..N 连续。
func TestFileReopenTraceAndContinue(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const n = 3000
	want := make([]Op, n)
	kinds := []string{"create", "rename", "chmod", "unlink", "write", "lookup"}
	for i := 0; i < n; i++ {
		op, err := l.Record(i%16+1, kinds[i%len(kinds)])
		if err != nil {
			t.Fatal(err)
		}
		want[i] = op
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Len() != n {
		t.Fatalf("重开记录数=%d，要求 %d", l2.Len(), n)
	}
	if gaps, missing := l2.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("重开核对 gaps=%d missing=%d", gaps, missing)
	}
	for _, o := range want {
		got, ok := l2.BySeq(o.Seq)
		if !ok || got != o {
			t.Fatalf("重开回溯序号 %d 失败：%+v ok=%v want=%+v", o.Seq, got, ok, o)
		}
	}
	// 续写 500 条，序号必须从 n+1 开始。
	const more = 500
	for i := 0; i < more; i++ {
		op, err := l2.Record(17, "continue")
		if err != nil {
			t.Fatal(err)
		}
		if op.Seq != n+i+1 {
			t.Fatalf("续写序号=%d，要求 %d（重启后序号回退/复用）", op.Seq, n+i+1)
		}
	}
	if err := l2.Close(); err != nil {
		t.Fatal(err)
	}

	l3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l3.Close()
	if l3.Len() != n+more {
		t.Fatalf("二次重开记录数=%d，要求 %d", l3.Len(), n+more)
	}
	if gaps, missing := l3.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("二次重开 gaps=%d missing=%d", gaps, missing)
	}
	if o, ok := l3.BySeq(n + more); !ok || o.Kind != "continue" {
		t.Fatalf("最后一条续写记录回溯错误：%+v %v", o, ok)
	}
	if c := l3.Count(17); c != more {
		t.Fatalf("inode 17 计数=%d，要求 %d", c, more)
	}
}

// TestSegmentRotationCompression 验证段轮转、后台 gzip 封存、
// 物理占用小于压缩前逻辑字节，且压缩段重放后记录一条不丢。
func TestSegmentRotationCompression(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, WithSegmentBytes(64<<10), WithCompression(true))
	if err != nil {
		t.Fatal(err)
	}
	const n = 3000
	want := make([]Op, n)
	for i := 0; i < n; i++ {
		kind := fmt.Sprintf("audit-kind-%04d-%s", i%16, strings.Repeat("x", 40))
		op, err := l.Record(i%8+1, kind)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = op
	}
	rawBytes := l.WrittenBytes()
	if err := l.Close(); err != nil { // 等待后台压缩全部完成
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Join(dir, segDirName))
	if err != nil {
		t.Fatal(err)
	}
	var gz, rawLeft, active int
	for _, e := range entries {
		_, kind, ok := parseSegName(e.Name())
		if !ok {
			continue
		}
		switch kind {
		case 'G':
			gz++
		case 'R':
			rawLeft++
		case 'L':
			active++
		}
	}
	if gz < 3 {
		t.Fatalf("压缩封存段只有 %d 个，期望至少 3 个（轮转未发生？）", gz)
	}
	if rawLeft != 0 {
		t.Fatalf("仍有 %d 个未压缩 .raw 段，后台压缩未收敛", rawLeft)
	}
	if active != 1 {
		t.Fatalf("活跃段数量=%d，要求 1", active)
	}
	usage := l.DiskUsage()
	t.Logf("轮转压缩：gz 段=%d，逻辑帧字节=%d，物理占用=%d，压缩比=%.2fx",
		gz, rawBytes, usage, float64(rawBytes)/float64(usage))
	if usage >= rawBytes {
		t.Fatalf("压缩后物理占用 %d 未小于逻辑字节 %d", usage, rawBytes)
	}

	l2, err := Open(dir, WithSegmentBytes(64<<10))
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if l2.Len() != n {
		t.Fatalf("压缩段重放记录数=%d，要求 %d", l2.Len(), n)
	}
	if gaps, missing := l2.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("压缩段重放 gaps=%d missing=%d", gaps, missing)
	}
	for _, o := range want {
		got, ok := l2.BySeq(o.Seq)
		if !ok || got != o {
			t.Fatalf("压缩段回溯序号 %d 失败", o.Seq)
		}
	}
}

// TestTornTailRecovery 模拟崩溃在活跃段尾部留下垃圾/撕裂帧：
// 重开必须截断坏尾巴、恢复全部已提交记录，且序号接续不回退。
func TestTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const n = 200
	want := make([]Op, n)
	for i := range want {
		op, err := l.Record(1, "op")
		if err != nil {
			t.Fatal(err)
		}
		want[i] = op
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	active := filepath.Join(dir, segDirName, "seg-000001.log")
	f, err := os.OpenFile(active, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("GARBAGE-TAIL-BYTES"); err != nil {
		t.Fatal(err)
	}
	var hdr [frameHeaderLen]byte
	copy(hdr[:4], []byte{frameMagic0, frameMagic1, frameMagic2, frameMagic3})
	binary.LittleEndian.PutUint32(hdr[4:], 100000) // 声明超大 body
	if _, err := f.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 10)); err != nil { // 只给 10 字节 body
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	l2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Len() != n {
		t.Fatalf("撕裂恢复后记录数=%d，要求 %d（坏尾巴应被截断）", l2.Len(), n)
	}
	for _, o := range want {
		if got, ok := l2.BySeq(o.Seq); !ok || got != o {
			t.Fatalf("恢复后序号 %d 回溯失败", o.Seq)
		}
	}
	op, err := l2.Record(1, "after-recovery")
	if err != nil {
		t.Fatal(err)
	}
	if op.Seq != n+1 {
		t.Fatalf("恢复后续写序号=%d，要求 %d", op.Seq, n+1)
	}
	if err := l2.Close(); err != nil {
		t.Fatal(err)
	}

	l3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l3.Close()
	if l3.Len() != n+1 {
		t.Fatalf("再次重开记录数=%d，要求 %d", l3.Len(), n+1)
	}
	if _, ok := l3.BySeq(n + 1); !ok {
		t.Fatal("恢复后续写的记录丢失")
	}
}

// pseudoRandomKind 生成确定性、低压缩率的 kind，用于真正触发容量回收。
func pseudoRandomKind(i int) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("kind-%06d-", i))
	x := uint64(i+1) * 2654435761
	for b.Len() < 220 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b.WriteByte(byte('a' + x%26))
	}
	return b.String()
}

// TestMaxBytesReclamation 验证 2GiB 容量策略的安全阀门：
// 极小上限 + 小段阈值 + 低压缩率数据下，目录占用被收敛到上限内，
// 最老封存段被回收，而序号水位保证重开后不复用序号。
func TestMaxBytesReclamation(t *testing.T) {
	dir := t.TempDir()
	const capBytes = int64(200 << 10)
	l, err := Open(dir,
		WithSegmentBytes(8<<10),
		WithMaxBytes(capBytes),
		WithCompression(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	const n = 4000
	for i := 0; i < n; i++ {
		if _, err := l.Record(i%16+1, pseudoRandomKind(i)); err != nil {
			t.Fatal(err)
		}
	}
	if l.Len() != n {
		t.Fatalf("进程内记录数=%d，要求 %d", l.Len(), n)
	}
	if gaps, missing := l.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("回收期间进程内核对 gaps=%d missing=%d", gaps, missing)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	usage := l.DiskUsage()
	t.Logf("容量回收后目录占用=%d（上限 %d），逻辑帧=%d", usage, capBytes, l.WrittenBytes())
	if usage > capBytes {
		t.Fatalf("Close 后占用 %d 超过上限 %d", usage, capBytes)
	}

	entries, _ := os.ReadDir(filepath.Join(dir, segDirName))
	var gzRemaining int
	for _, e := range entries {
		if _, kind, ok := parseSegName(e.Name()); ok && kind == 'G' {
			gzRemaining++
		}
	}
	if gzRemaining >= 100 {
		t.Fatalf("仍保留 %d 个 gz 段，说明最老段回收未发生", gzRemaining)
	}
	t.Logf("回收后保留 gz 段=%d", gzRemaining)

	// 重开：meta 水位为 n+1，即使老段已删除也不得复用序号。
	l2, err := Open(dir,
		WithSegmentBytes(8<<10),
		WithMaxBytes(capBytes),
		WithCompression(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	op, err := l2.Record(999, "after-eviction")
	if err != nil {
		t.Fatal(err)
	}
	if op.Seq != n+1 {
		t.Fatalf("淘汰旧段后新序号=%d，要求水位 %d（序号被复用）", op.Seq, n+1)
	}
	if err := l2.Close(); err != nil {
		t.Fatal(err)
	}
	if u := l2.DiskUsage(); u > capBytes {
		t.Fatalf("二次 Close 后占用 %d 超过上限 %d", u, capBytes)
	}
}

// TestLongRunReopenCycles 模拟长期运行：12 轮打开-写入-关闭，
// 每轮都经历段增长/轮转/重放，累计序号始终连续、零缺失。
func TestLongRunReopenCycles(t *testing.T) {
	dir := t.TempDir()
	const cycles, perCycle = 12, 250
	var l *Log
	for c := 0; c < cycles; c++ {
		var err error
		l, err = Open(dir, WithSegmentBytes(64<<10))
		if err != nil {
			t.Fatalf("第 %d 轮 Open 失败：%v", c, err)
		}
		wantLen := c * perCycle
		if l.Len() != wantLen {
			t.Fatalf("第 %d 轮打开记录数=%d，要求 %d", c, l.Len(), wantLen)
		}
		if gaps, missing := l.Check(); gaps != 0 || missing != 0 {
			t.Fatalf("第 %d 轮打开核对 gaps=%d missing=%d", c, gaps, missing)
		}
		for i := 0; i < perCycle; i++ {
			if _, err := l.Record(i%8+1, "long-run"); err != nil {
				t.Fatalf("第 %d 轮写入失败：%v", c, err)
			}
		}
		if err := l.Close(); err != nil {
			t.Fatalf("第 %d 轮 Close 失败：%v", c, err)
		}
	}

	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	total := cycles * perCycle
	if l.Len() != total {
		t.Fatalf("最终记录数=%d，要求 %d", l.Len(), total)
	}
	if gaps, missing := l.Check(); gaps != 0 || missing != 0 {
		t.Fatalf("长稳最终核对 gaps=%d missing=%d", gaps, missing)
	}
	if _, ok := l.BySeq(1); !ok {
		t.Fatal("首条记录在多轮重开后丢失")
	}
	if _, ok := l.BySeq(total); !ok {
		t.Fatal("末条记录丢失")
	}
	if segs := l.Segments(); len(segs) < 2 {
		t.Fatalf("长期运行应产生多个段，实际 %d", len(segs))
	} else {
		t.Logf("长期运行后段数=%d", len(segs))
	}
}

// TestWriteLatencyPercentileGate 要求文件日志写入的 p99 耗时不超过 1ms。
// 用百分位而非单次最大值做闸门，避免调度抖动误报；单次最大值一并记录。
func TestWriteLatencyPercentileGate(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, WithSegmentBytes(256<<10))
	if err != nil {
		t.Fatal(err)
	}
	const n = 20000
	kinds := []string{"create", "rename", "chmod", "unlink", "write", "lookup"}
	ns := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if _, err := l.Record(i%32+1, kinds[i%len(kinds)]); err != nil {
			t.Fatal(err)
		}
		ns = append(ns, int64(time.Since(start)))
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	p50, p95, p99, max := sortDurations(ns)
	t.Logf("文件写入 n=%d p50=%s p95=%s p99=%s max=%s", n, p50, p95, p99, max)
	if p99 > time.Millisecond {
		t.Fatalf("写入 p99=%s 超过 1ms 闸门（事故值为 9ms）", p99)
	}
}

// TestLatencyNoDegradationAcrossSegments 对照日志增长前后的写入耗时：
// 最后一批的 p50 不得显著高于首批，且 p99 仍在 1ms 内，
// 覆盖“写到 6GB 后 0.1ms 涨到 9ms”的退化模式。
func TestLatencyNoDegradationAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, WithSegmentBytes(64<<10))
	if err != nil {
		t.Fatal(err)
	}
	const batches, perBatch = 20, 1000
	var first, last []int64
	for b := 0; b < batches; b++ {
		batch := make([]int64, 0, perBatch)
		for i := 0; i < perBatch; i++ {
			start := time.Now()
			if _, err := l.Record(i%16+1, "stable-write"); err != nil {
				t.Fatal(err)
			}
			batch = append(batch, int64(time.Since(start)))
		}
		if b == 0 {
			first = batch
		}
		if b == batches-1 {
			last = batch
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	fp50, _, fp99, _ := sortDurations(first)
	lp50, _, lp99, lmax := sortDurations(last)
	t.Logf("首批 p50=%s p99=%s；末批 p50=%s p99=%s max=%s", fp50, fp99, lp50, lp99, lmax)
	if lp99 > time.Millisecond {
		t.Fatalf("日志增长后末批 p99=%s 超过 1ms", lp99)
	}
	if lp50 > fp50*5 && lp50 > 200*time.Microsecond {
		t.Fatalf("末批 p50=%s 相对首批 %s 显著退化", lp50, fp50)
	}
}
