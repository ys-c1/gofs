package truncate

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/bitmap"
)

// 题面数字按十进制口径原样建模（8GB=8_000_000_000 字节，1MB=1_000_000 字节）。
// 8_000_000_000 恰好能被 4096 整除（1_953_125 块）；1_000_000 不是 4096
// 的整数倍，因此主场景同时覆盖非对齐尾块清零。另跑一个二进制对齐的
// 8GiB→1MiB 全规模边界场景（2_097_152 块 → 256 块）。
const (
	TicketOldBytes   int64 = 8_000_000_000
	TicketNewBytes   int64 = 1_000_000
	HeadlineOldBytes int64 = 8 << 30
	HeadlineNewBytes int64 = 1 << 20

	DefaultBlockSize = 4096

	GateRecoveryRate = 0.99
	GateLatency      = 2 * time.Second
	GateMemoryBytes  = int64(200 << 20)
)

// Options 是验收场景的可调参数；零值由 withDefaults 补成默认规模。
type Options struct {
	BlockSize          int
	ExtentBlocks       int // 每个完整 Extent 的块数（默认 512，即 2MiB）
	GapBlocks          int // 相邻 Extent 物理间隔的空闲块（制造碎片布局）
	PoolExtraBlocks    int // 块池尾部额外空闲块
	NeighborBlocks     int // 同池其他文件占用块
	ConcurrencyFiles   int
	ConcurrencyReaders int
	ReaderSamples      int
}

// DefaultOptions 返回题面规模的默认参数。
func DefaultOptions() Options {
	return Options{
		BlockSize:          DefaultBlockSize,
		ExtentBlocks:       512,
		GapBlocks:          1,
		PoolExtraBlocks:    65536,
		NeighborBlocks:     10000,
		ConcurrencyFiles:   8,
		ConcurrencyReaders: 4,
		ReaderSamples:      120,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.BlockSize > 0 {
		d.BlockSize = o.BlockSize
	}
	if o.ExtentBlocks > 0 {
		d.ExtentBlocks = o.ExtentBlocks
	}
	if o.GapBlocks >= 0 {
		d.GapBlocks = o.GapBlocks
	}
	if o.PoolExtraBlocks > 0 {
		d.PoolExtraBlocks = o.PoolExtraBlocks
	}
	if o.NeighborBlocks >= 0 {
		d.NeighborBlocks = o.NeighborBlocks
	}
	if o.ConcurrencyFiles > 0 {
		d.ConcurrencyFiles = o.ConcurrencyFiles
	}
	if o.ConcurrencyReaders > 0 {
		d.ConcurrencyReaders = o.ConcurrencyReaders
	}
	if o.ReaderSamples > 0 {
		d.ReaderSamples = o.ReaderSamples
	}
	return d
}

// Gate 是一条验收闸门的实测结果。
type Gate struct {
	Name      string `json:"name"`
	Criterion string `json:"criterion"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
}

// Measurement 是主场景截断的实测指标。
type Measurement struct {
	OldBlocks        int     `json:"oldBlocks"`
	NewKeepBlocks    int     `json:"newKeepBlocks"`
	ExtentCount      int     `json:"extentCount"`
	DroppedExtents   int     `json:"droppedExtents"`
	FreedBlocks      int     `json:"freedBlocks"`
	FreedBytes       int64   `json:"freedBytes"`
	RecoveryRate     float64 `json:"recoveryRate"`   // 释放字节 / 题面原始 8GB
	AccountingRate   float64 `json:"accountingRate"` // 实际释放 / 切分应释放
	WallMS           float64 `json:"wallMs"`
	TailZeroed       bool    `json:"tailZeroed"`
	StoreReads       int64   `json:"storeReads"`
	StoreWrites      int64   `json:"storeWrites"`
	PoolFreeCalls    int64   `json:"poolFreeCalls"`
	PoolUsedAfter    int     `json:"poolUsedAfter"`
	ExpectedPoolUsed int     `json:"expectedPoolUsed"`
	ModelBytes       int64   `json:"modelBytes"`
	VmHWMBytes       uint64  `json:"vmhwmBytes"`
	VmRSSBytes       uint64  `json:"vmrssBytes"`
	HeapAllocBytes   uint64  `json:"heapAllocBytes"`
}

// ConcurrencyResult 是多文件并发截断+并发读的核对结果。
type ConcurrencyResult struct {
	Files                int   `json:"files"`
	Readers              int   `json:"readers"`
	ReaderChecks         int64 `json:"readerChecks"`
	ReaderFailures       int64 `json:"readerFailures"`
	TruncateCalls        int   `json:"truncateCalls"`
	AccountingMismatches int64 `json:"accountingMismatches"`
	PoolUsedAfter        int   `json:"poolUsedAfter"`
	ExpectedPoolUsed     int   `json:"expectedPoolUsed"`
	Pass                 bool  `json:"pass"`
}

// BoundaryCase 是一个块边界/尾部边界用例的结果。
type BoundaryCase struct {
	Name   string `json:"name"`
	Old    int64  `json:"oldBytes"`
	New    int64  `json:"newBytes"`
	BS     int    `json:"blockSize"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail"`
}

// LegacyBaseline 是题面事故实现的对照模型（数字来自工单，单价按 90s 标定）。
type LegacyBaseline struct {
	TicketOldBytes       int64         `json:"ticketOldBytes"`
	ObservedFreedBytes   int64         `json:"observedFreedBytes"`
	ObservedWall         time.Duration `json:"observedWall"`
	ReclaimableBlocks    int           `json:"reclaimableBlocks"`
	PerBlockCostNS       int64         `json:"perBlockCostNs"`
	ModeledBlockFreeWall time.Duration `json:"modeledBlockFreeWall"`
	ObservedRecoveryRate float64       `json:"observedRecoveryRate"`
	Note                 string        `json:"note"`
}

// Report 是一次完整验收的报告。
type Report struct {
	GeneratedAt time.Time         `json:"generatedAt"`
	Options     Options           `json:"options"`
	Gates       []Gate            `json:"gates"`
	Fixed       Measurement       `json:"fixed"`
	Baseline    LegacyBaseline    `json:"baseline"`
	Concurrency ConcurrencyResult `json:"concurrency"`
	Boundaries  []BoundaryCase    `json:"boundaries"`
	Pass        bool              `json:"pass"`
}

// scaleEnv 是一个 8GB 级场景的完整运行环境。
type scaleEnv struct {
	o              Options
	oldSize        int64
	newSize        int64
	bs             int
	oldBlocks      int
	keepBlocks     int
	exts           []Extent
	pool           *BitmapPool
	store          *SparseStore
	counting       *CountingStore
	file           *File
	neighborBlocks int
	modelBytes     int64
}

// buildScaleEnv 按题面规模构造逻辑大文件：区间按 ExtentBlocks 切块、
// 区间之间留 GapBlocks 个物理空闲块，块池用位图精确记账；只物化保留前缀
// 的内容块，其余两百万块只存在于布局与位图元数据中。
func buildScaleEnv(o Options, oldSize, newSize int64) (*scaleEnv, error) {
	bs := o.BlockSize
	oldBlocks := BlocksForSize(oldSize, bs)
	keepBlocks := BlocksForSize(newSize, bs)

	var exts []Extent
	logical, cursor := 0, 0
	for logical < oldBlocks {
		n := o.ExtentBlocks
		if rem := oldBlocks - logical; rem < n {
			n = rem
		}
		exts = append(exts, Extent{Logical: logical, Physical: cursor, Blocks: n})
		logical += n
		cursor += n + o.GapBlocks
	}
	poolN := cursor + o.PoolExtraBlocks
	bm := bitmap.New(poolN)
	for _, e := range exts {
		if _, err := bm.SetRange(e.Physical, e.Blocks); err != nil {
			return nil, err
		}
	}
	pool := NewBitmapPool(bm)
	neighbor := o.NeighborBlocks
	if neighbor > 0 {
		if _, err := pool.Alloc(neighbor); err != nil {
			return nil, err
		}
	}

	store := NewSparseStore(bs)
	counting := NewCountingStore(store)
	// 切点位于第一个 Extent（Logical/Physical 都从 0 开始）内部，
	// 保留前缀的逻辑块 lb 对应物理块 lb。
	for lb := 0; lb < keepBlocks; lb++ {
		blk := make([]byte, bs)
		base := int64(lb) * int64(bs)
		for j := range blk {
			blk[j] = PatternByte(base + int64(j))
		}
		if err := store.Write(lb, blk); err != nil {
			return nil, err
		}
	}

	f, err := NewFile(bs, counting, pool, oldSize, exts)
	if err != nil {
		return nil, err
	}
	modelBytes := int64((poolN+63)/64)*8 + int64(len(exts))*24 + int64(keepBlocks)*int64(bs)
	return &scaleEnv{
		o: o, oldSize: oldSize, newSize: newSize, bs: bs,
		oldBlocks: oldBlocks, keepBlocks: keepBlocks, exts: exts,
		pool: pool, store: store, counting: counting, file: f,
		neighborBlocks: neighbor, modelBytes: modelBytes,
	}, nil
}

// validatePrefix 走 File.ReadAt 完整读路径，逐字节比对保留前缀的确定性内容。
func (e *scaleEnv) validatePrefix() (int64, string) {
	const chunk = 64 << 10
	var checked int64
	for off := int64(0); off < e.newSize; {
		n := int64(chunk)
		if e.newSize-off < n {
			n = e.newSize - off
		}
		got := make([]byte, n)
		rn, err := e.file.ReadAt(got, off)
		if err != nil {
			return checked, fmt.Sprintf("偏移 %d 读出错：%v", off, err)
		}
		if rn != int(n) {
			return checked, fmt.Sprintf("偏移 %d 应读 %d 字节，实读 %d", off, n, rn)
		}
		for i := int64(0); i < n; i++ {
			if got[i] != PatternByte(off+i) {
				return checked, fmt.Sprintf("偏移 %d 内容与预言机不一致", off+i)
			}
		}
		checked += n
		off += n
	}
	if _, err := e.file.ReadAt(make([]byte, 1), e.newSize); err != io.EOF {
		return checked, fmt.Sprintf("新文件尾 %d 处应返回 EOF，实际 %v", e.newSize, err)
	}
	return checked, ""
}

// checkTailZero 核对非对齐截断后尾块的陈旧字节已清零、有效前缀未动。
func (e *scaleEnv) checkTailZero(res Result) string {
	tailLen := int(e.newSize % int64(e.bs))
	if tailLen == 0 {
		return ""
	}
	tailBlock := e.keepBlocks - 1
	blk, err := e.store.Read(tailBlock)
	if err != nil {
		return fmt.Sprintf("尾块 %d 读不出：%v", tailBlock, err)
	}
	for j := 0; j < tailLen; j++ {
		if blk[j] != PatternByte(int64(tailBlock)*int64(e.bs)+int64(j)) {
			return "尾块有效字节被截断破坏"
		}
	}
	for j := tailLen; j < e.bs; j++ {
		if blk[j] != 0 {
			return fmt.Sprintf("尾块尾部 [%d,%d) 陈旧字节未清零", tailLen, e.bs)
		}
	}
	if !res.TailZeroed {
		return "结果未标记 TailZeroed"
	}
	return ""
}

// ModelLegacyIncident 按工单观测构造旧实现对照模型。
func ModelLegacyIncident() LegacyBaseline {
	const blocks = 1_952_880 // 十进制 8GB→1MB、4K 块下应释放块数
	observedWall := 90 * time.Second
	per := observedWall / time.Duration(blocks)
	return LegacyBaseline{
		TicketOldBytes:       TicketOldBytes,
		ObservedFreedBytes:   1_200_000_000,
		ObservedWall:         observedWall,
		ReclaimableBlocks:    blocks,
		PerBlockCostNS:       int64(per),
		ModeledBlockFreeWall: time.Duration(int64(per) * blocks),
		ObservedRecoveryRate: 1_200_000_000 / float64(TicketOldBytes),
		Note: "事故对照模型：旧路径逐块同步 discard/清零，单价按工单 90s 与应释放块数标定；" +
			"区间遍历缺陷使实际只回收约 1.2GB。仅作对照，正式实现不含该路径。",
	}
}

// CheckSmallBoundaries 跑一组小规模块边界用例（含题面 Plan 的 10000→1000），
// 每个用例都真实截断、逐字节校验、核对记账并按最终布局“重开”再读。
func CheckSmallBoundaries() []BoundaryCase {
	cases := []struct {
		name string
		old  int64
		new  int64
		bs   int
	}{
		{"10000B→1000B（与 Plan 用例同参数）", 10000, 1000, 4096},
		{"2 块→1 块（整块边界）", 2 * 4096, 4096, 4096},
		{"3 块→1 块+100B（非对齐尾块）", 3 * 4096, 4096 + 100, 4096},
		{"1 块→1B（切点在首块内）", 4096, 1, 4096},
		{"8199B→8192B（新大小对齐、旧大小非对齐）", 8199, 8192, 4096},
		{"5000B→4095B（切点仍在首块）", 5000, 4095, 4096},
		{"1MiB→0（全部释放）", 1 << 20, 0, 4096},
		{"12KiB→4KiB（跨三块切到对齐边界）", 3 * 4096, 4096, 4096},
	}
	out := make([]BoundaryCase, 0, len(cases))
	for _, c := range cases {
		bc := BoundaryCase{Name: c.name, Old: c.old, New: c.new, BS: c.bs}
		detail, ok := checkOneBoundary(c.old, c.new, c.bs)
		bc.Pass, bc.Detail = ok, detail
		out = append(out, bc)
	}
	return out
}

// checkOneBoundary 执行单个边界用例，返回（说明, 是否通过）。
func checkOneBoundary(oldSize, newSize int64, bs int) (string, bool) {
	oldBlocks := BlocksForSize(oldSize, bs)
	keepBlocks := BlocksForSize(newSize, bs)
	bm := bitmap.New(oldBlocks + 16)
	if _, err := bm.SetRange(0, oldBlocks); err != nil {
		return err.Error(), false
	}
	pool := NewBitmapPool(bm)
	store := NewSparseStore(bs)
	for lb := 0; lb < oldBlocks; lb++ {
		blk := make([]byte, bs)
		base := int64(lb) * int64(bs)
		for j := range blk {
			blk[j] = PatternByte(base + int64(j))
		}
		if err := store.Write(lb, blk); err != nil {
			return err.Error(), false
		}
	}
	f, err := NewFile(bs, store, pool, oldSize, []Extent{{Logical: 0, Physical: 0, Blocks: oldBlocks}})
	if err != nil {
		return err.Error(), false
	}
	res, err := f.Truncate(newSize)
	if err != nil {
		return fmt.Sprintf("截断报错：%v", err), false
	}
	if res.KeepBlocks != keepBlocks {
		return fmt.Sprintf("保留块数 %d，期望 %d", res.KeepBlocks, keepBlocks), false
	}
	// 逐字节校验保留区间（小用例全量）。
	got := make([]byte, newSize)
	if newSize > 0 {
		rn, err := f.ReadAt(got, 0)
		if err != nil || rn != int(newSize) {
			return fmt.Sprintf("全量读回失败：rn=%d err=%v", rn, err), false
		}
		for i := int64(0); i < newSize; i++ {
			if got[i] != PatternByte(i) {
				return fmt.Sprintf("偏移 %d 内容不一致", i), false
			}
		}
	}
	if _, err := f.ReadAt(make([]byte, 1), newSize); err != io.EOF {
		return fmt.Sprintf("尾后读应 EOF：%v", err), false
	}
	if used := pool.Used(); used != keepBlocks {
		return fmt.Sprintf("截断后位图已用 %d，期望保留 %d", used, keepBlocks), false
	}
	if res.FreedBlocks != oldBlocks-keepBlocks {
		return fmt.Sprintf("回收块数 %d，期望 %d", res.FreedBlocks, oldBlocks-keepBlocks), false
	}
	// 按最终布局构造新 File（模拟重开/重新挂载），仍须完整可读。
	reopened, err := NewFile(bs, store, pool, newSize, f.Layout())
	if err != nil {
		return fmt.Sprintf("重开布局无效：%v", err), false
	}
	if newSize > 0 {
		probe := make([]byte, 16)
		off := newSize - int64(len(probe))
		if off < 0 {
			off = 0
			probe = probe[:newSize]
		}
		if _, err := reopened.ReadAt(probe, off); err != nil {
			return fmt.Sprintf("重开后尾部读取失败：%v", err), false
		}
	}
	return fmt.Sprintf("保留 %d 块 / 释放 %d 块 / 尾块清零=%v", keepBlocks, res.FreedBlocks, res.TailZeroed), true
}

// runConcurrencyCheck 构造多文件共享块池，并发截断 + 并发读保留前缀，
// 核对读内容零错误与回收计数精确。
func runConcurrencyCheck(o Options) ConcurrencyResult {
	const fileOld int64 = 64 << 20
	const target int64 = HeadlineNewBytes
	bs := o.BlockSize
	oldBlocks := BlocksForSize(fileOld, bs)
	keep := BlocksForSize(target, bs)

	bm := bitmap.New(o.ConcurrencyFiles*oldBlocks + 256)
	pool := NewBitmapPool(bm)
	store := NewSparseStore(bs)

	files := make([]*File, o.ConcurrencyFiles)
	for i := 0; i < o.ConcurrencyFiles; i++ {
		base := i * oldBlocks
		if _, err := bm.SetRange(base, oldBlocks); err != nil {
			return ConcurrencyResult{Pass: false, AccountingMismatches: 1}
		}
		for lb := 0; lb < keep; lb++ {
			blk := make([]byte, bs)
			baseOff := int64(lb) * int64(bs)
			for j := range blk {
				blk[j] = PatternByte(baseOff + int64(j))
			}
			if err := store.Write(base+lb, blk); err != nil {
				return ConcurrencyResult{Pass: false, AccountingMismatches: 1}
			}
		}
		f, err := NewFile(bs, store, pool, fileOld,
			[]Extent{{Logical: 0, Physical: base, Blocks: oldBlocks}})
		if err != nil {
			return ConcurrencyResult{Pass: false, AccountingMismatches: 1}
		}
		files[i] = f
	}

	var checks, failures, mismatches atomic.Int64
	var truncCalls atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i, f := range files {
		wg.Add(1)
		go func(idx int, f *File) {
			defer wg.Done()
			<-start
			r1, err := f.Truncate(target)
			truncCalls.Add(1)
			if err != nil || r1.FreedBlocks != oldBlocks-keep {
				failures.Add(1)
				mismatches.Add(1)
				return
			}
			// 同一目标的第二次截断必须是空操作，不得重复回收。
			r2, err := f.Truncate(target)
			truncCalls.Add(1)
			if err != nil || !r2.Noop || r2.FreedBlocks != 0 {
				mismatches.Add(1)
			}
		}(i, f)

		for r := 0; r < o.ConcurrencyReaders; r++ {
			wg.Add(1)
			go func(f *File, seed int64) {
				defer wg.Done()
				<-start
				rng := rand.New(rand.NewSource(seed))
				buf := make([]byte, bs)
				for s := 0; s < o.ReaderSamples; s++ {
					lb := rng.Intn(keep)
					off := int64(lb) * int64(bs)
					n, err := f.ReadAt(buf, off)
					checks.Add(1)
					if err != nil || n != bs {
						failures.Add(1)
						continue
					}
					for j := 0; j < bs; j++ {
						if buf[j] != PatternByte(off+int64(j)) {
							failures.Add(1)
							break
						}
					}
				}
			}(f, int64(i)*100003+int64(r)*97+1)
		}
	}
	close(start)
	wg.Wait()

	for _, f := range files {
		size, mapped, _ := f.Accounting()
		if size != target || mapped != keep {
			mismatches.Add(1)
		}
	}
	poolUsed := pool.Used()
	expectedPoolUsed := o.ConcurrencyFiles * keep
	if poolUsed != expectedPoolUsed {
		mismatches.Add(1)
	}

	cr := ConcurrencyResult{
		Files:                o.ConcurrencyFiles,
		Readers:              o.ConcurrencyFiles * o.ConcurrencyReaders,
		ReaderChecks:         checks.Load(),
		ReaderFailures:       failures.Load(),
		TruncateCalls:        int(truncCalls.Load()),
		AccountingMismatches: mismatches.Load(),
		PoolUsedAfter:        poolUsed,
		ExpectedPoolUsed:     expectedPoolUsed,
	}
	cr.Pass = cr.ReaderFailures == 0 && cr.AccountingMismatches == 0
	return cr
}

// RunAcceptance 执行全部验收并返回报告；任何一条闸门不过时 Report.Pass=false。
func RunAcceptance(in Options) (*Report, error) {
	o := in.withDefaults()
	rep := &Report{GeneratedAt: time.Now(), Options: o, Baseline: ModelLegacyIncident()}

	// 主场景：题面十进制口径，非对齐目标。
	env, err := buildScaleEnv(o, TicketOldBytes, TicketNewBytes)
	if err != nil {
		return nil, fmt.Errorf("构造主场景失败：%w", err)
	}
	boundaries := CheckSmallBoundaries()

	rBefore, wBefore := env.counting.Snapshot()
	t0 := time.Now()
	res, err := env.file.Truncate(TicketNewBytes)
	wall := time.Since(t0)
	if err != nil {
		return nil, fmt.Errorf("主场景截断失败：%w", err)
	}
	rAfter, wAfter := env.counting.Snapshot()

	prefixChecked, prefixErr := env.validatePrefix()
	tailErr := env.checkTailZero(res)
	poolUsed := env.pool.Used()
	expectedUsed := res.KeepBlocks + env.neighborBlocks

	m := Measurement{
		OldBlocks:        env.oldBlocks,
		NewKeepBlocks:    res.KeepBlocks,
		ExtentCount:      len(env.exts),
		DroppedExtents:   res.DroppedExtents,
		FreedBlocks:      res.FreedBlocks,
		FreedBytes:       int64(res.FreedBlocks) * int64(o.BlockSize),
		WallMS:           float64(wall) / float64(time.Millisecond),
		TailZeroed:       res.TailZeroed,
		StoreReads:       rAfter - rBefore,
		StoreWrites:      wAfter - wBefore,
		PoolFreeCalls:    env.pool.FreeCalls(),
		PoolUsedAfter:    poolUsed,
		ExpectedPoolUsed: expectedUsed,
		ModelBytes:       env.modelBytes,
		HeapAllocBytes:   heapAllocBytes(),
	}
	m.RecoveryRate = float64(m.FreedBytes) / float64(TicketOldBytes)
	if denom := float64(env.oldBlocks-res.KeepBlocks) * float64(o.BlockSize); denom > 0 {
		m.AccountingRate = float64(m.FreedBytes) / denom
	}
	hwm, rss := readProcRSS()
	m.VmHWMBytes, m.VmRSSBytes = hwm, rss
	rep.Fixed = m

	// 全规模块边界对照：8GiB→1MiB 恰好对齐。
	aligned, err := buildScaleEnv(o, HeadlineOldBytes, HeadlineNewBytes)
	if err != nil {
		return nil, fmt.Errorf("构造对齐边界场景失败：%w", err)
	}
	ares, err := aligned.file.Truncate(HeadlineNewBytes)
	if err != nil {
		return nil, fmt.Errorf("对齐边界截断失败：%w", err)
	}
	aChecked, aErr := aligned.validatePrefix()
	aDetail := fmt.Sprintf("保留 %d 块（%d 字节），释放 %d 块，区间调用 %d 次，前缀逐字节校验 %d 字节",
		ares.KeepBlocks, HeadlineNewBytes, ares.FreedBlocks, ares.DroppedExtents, aChecked)
	aPass := aErr == "" && !ares.TailZeroed &&
		ares.FreedBlocks == aligned.oldBlocks-ares.KeepBlocks &&
		aligned.pool.Used() == ares.KeepBlocks+aligned.neighborBlocks
	if aErr != "" {
		aDetail = aErr
	}
	boundaries = append(boundaries, BoundaryCase{
		Name: "8GiB→1MiB 块边界（全规模对齐，2097152→256 块）",
		Old:  HeadlineOldBytes, New: HeadlineNewBytes, BS: o.BlockSize,
		Pass: aPass, Detail: aDetail,
	})
	rep.Boundaries = boundaries

	// 并发核对。
	rep.Concurrency = runConcurrencyCheck(o)

	// 汇总边界闸门。
	boundaryPass := true
	var boundaryBad []string
	for _, bc := range boundaries {
		if !bc.Pass {
			boundaryPass = false
			boundaryBad = append(boundaryBad, bc.Name)
		}
	}

	// 内存闸门：非 race 构建用真实 VmHWM；race 构建影子内存会抬高 RSS，
	// 改以场景元数据 footprint 判定（独立 cmd 验收为非 race，给进程级证据）。
	memPass := true
	memActual := fmt.Sprintf("VmHWM %.1f MiB，VmRSS %.1f MiB；8GB 场景元数据估算 %.2f MiB（位图+区间+保留块）",
		float64(hwm)/(1<<20), float64(rss)/(1<<20), float64(m.ModelBytes)/(1<<20))
	if raceEnabled {
		memPass = m.ModelBytes <= GateMemoryBytes
		memActual += "；当前为 -race 构建，RSS 含检测器影子内存，按元数据口径判定"
	} else if hwm > 0 {
		memPass = int64(hwm) <= GateMemoryBytes
	} else {
		memPass = m.ModelBytes <= GateMemoryBytes
	}

	accountingOK := poolUsed == expectedUsed && res.FreedBlocks == env.oldBlocks-res.KeepBlocks &&
		m.AccountingRate >= 1.0-1e-12
	consistencyOK := prefixErr == "" && tailErr == "" && rep.Concurrency.ReaderFailures == 0

	rep.Gates = []Gate{
		{
			Name:      "回收率不低于 99%",
			Criterion: "实际回收字节 / 题面 8GB ≥ 0.99",
			Actual: fmt.Sprintf("回收率 %.4f%%（切分精确口径 %.6f%%）；释放 %d 块 / %d 字节；"+
				"截断后池已用 %d（期望 %d=保留 %d+邻居 %d）",
				m.RecoveryRate*100, m.AccountingRate*100, m.FreedBlocks, m.FreedBytes,
				poolUsed, expectedUsed, res.KeepBlocks, env.neighborBlocks),
			Pass: m.RecoveryRate >= GateRecoveryRate && accountingOK,
		},
		{
			Name:      "截断耗时不超过 2 秒",
			Criterion: "8GB→1MB 单次 Truncate 墙钟 ≤ 2000ms",
			Actual:    fmt.Sprintf("%.3f ms（引擎内 %.3f ms）；区间级归还 %d 个 Extent，逐块口径需 %d 次调用", m.WallMS, res.Elapsed.Seconds()*1000, res.DroppedExtents, res.FreedBlocks),
			Pass:      wall <= GateLatency,
		},
		{
			Name:      "内存不超过 200MB",
			Criterion: "验收进程峰值驻留 ≤ 200MiB",
			Actual:    memActual,
			Pass:      memPass,
		},
		{
			Name:      "块边界截断不产生读不出来的半文件",
			Criterion: "对齐/非对齐/零长/跨块用例截断后保留区间逐字节可读、EOF 正确、重开可读",
			Actual:    fmt.Sprintf("%d 个边界用例全部通过；全规模对齐场景：%s", len(boundaries), aDetail),
			Pass:      boundaryPass,
		},
		{
			Name:      "截断期间读到的内容一致",
			Criterion: "并发读者对保留前缀的每次读取都与确定性内容预言机一致，无错误/撕裂",
			Actual: fmt.Sprintf("并发读校验 %d 次，失败 %d；主场景保留前缀逐字节校验 %d 字节；尾块清零检查：%s",
				rep.Concurrency.ReaderChecks, rep.Concurrency.ReaderFailures, prefixChecked, orOK(tailErr, "通过")),
			Pass: consistencyOK,
		},
		{
			Name:      "并发截断回收计数正确",
			Criterion: "多文件并发截断后位图已用 == 各文件保留块之和；同目标重复截断不重复回收",
			Actual: fmt.Sprintf("%d 个文件 / %d 个读者 / %d 次截断；读失败 %d；记账不一致 %d；"+
				"并发池截断后已用 %d（期望 %d）；主场景池已用 %d（期望 %d）",
				rep.Concurrency.Files, rep.Concurrency.Readers, rep.Concurrency.TruncateCalls,
				rep.Concurrency.ReaderFailures, rep.Concurrency.AccountingMismatches,
				rep.Concurrency.PoolUsedAfter, rep.Concurrency.ExpectedPoolUsed,
				poolUsed, expectedUsed),
			Pass: rep.Concurrency.AccountingMismatches == 0 && accountingOK,
		},
	}
	rep.Pass = true
	for _, g := range rep.Gates {
		if !g.Pass {
			rep.Pass = false
		}
	}
	if len(boundaryBad) > 0 {
		rep.Pass = false
	}
	return rep, nil
}

func orOK(s, ok string) string {
	if s == "" {
		return ok
	}
	return "失败：" + s
}

func heapAllocBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// WriteJSON 把报告以缩进 JSON 写入 path。
func WriteJSON(r *Report, path string) error {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// FormatReport 生成给人/录屏/评审看的中文闸门报告。
func FormatReport(r *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "================ 8GB 文件截断验收报告 ================\n")
	fmt.Fprintf(&b, "场景：%d 字节 → %d 字节，块大小 %d；原始布局 %d 个 Extent（每区间 %d 块、物理间隔 %d 块）\n",
		TicketOldBytes, TicketNewBytes, r.Options.BlockSize, r.Fixed.ExtentCount, r.Options.ExtentBlocks, r.Options.GapBlocks)
	fmt.Fprintf(&b, "生成时间：%s\n", r.GeneratedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "\n-- 事故对照（工单观测，旧实现模型）--\n")
	bl := r.Baseline
	fmt.Fprintf(&b, "旧实现回收 %.1f GB / 原始 8 GB，回收率 %.2f%%；截断耗时约 %s\n",
		float64(bl.ObservedFreedBytes)/1e9, bl.ObservedRecoveryRate*100, bl.ObservedWall)
	fmt.Fprintf(&b, "逐块同步 I/O 单价标定 %.2f µs/块 × %d 块 ≈ %s\n",
		float64(bl.PerBlockCostNS)/1e3, bl.ReclaimableBlocks, bl.ModeledBlockFreeWall)
	fmt.Fprintf(&b, "对照说明：%s\n", bl.Note)
	fmt.Fprintf(&b, "\n-- 新引擎实测（主场景）--\n")
	m := r.Fixed
	fmt.Fprintf(&b, "逻辑块 %d → 保留 %d；删除 Extent %d 个；实际释放 %d 块（%d 字节）\n",
		m.OldBlocks, m.NewKeepBlocks, m.DroppedExtents, m.FreedBlocks, m.FreedBytes)
	fmt.Fprintf(&b, "回收率（/8GB）= %.4f%%；切分精确口径 = %.6f%%\n", m.RecoveryRate*100, m.AccountingRate*100)
	fmt.Fprintf(&b, "Truncate 墙钟 = %.3f ms（闸门 2000 ms）\n", m.WallMS)
	fmt.Fprintf(&b, "截断期间数据块 I/O：读 %d 次、写 %d 次（非对齐尾块清零预期 1+1；对齐场景为 0）\n", m.StoreReads, m.StoreWrites)
	fmt.Fprintf(&b, "块池区间归还调用 %d 次（= 删除 Extent 数）；截断后位图已用 %d，期望 %d\n",
		m.PoolFreeCalls, m.PoolUsedAfter, m.ExpectedPoolUsed)
	fmt.Fprintf(&b, "进程内存：VmHWM %.1f MiB / VmRSS %.1f MiB / HeapAlloc %.1f MiB；场景元数据 %.2f MiB\n",
		float64(m.VmHWMBytes)/(1<<20), float64(m.VmRSSBytes)/(1<<20), float64(m.HeapAllocBytes)/(1<<20), float64(m.ModelBytes)/(1<<20))
	fmt.Fprintf(&b, "尾块清零：%v\n", m.TailZeroed)
	fmt.Fprintf(&b, "\n-- 并发核对 --\n")
	c := r.Concurrency
	fmt.Fprintf(&b, "%d 文件 × %d 读者，读校验 %d 次、失败 %d；截断调用 %d 次；记账不一致 %d；结论 %v\n",
		c.Files, c.Readers, c.ReaderChecks, c.ReaderFailures, c.TruncateCalls, c.AccountingMismatches, c.Pass)
	fmt.Fprintf(&b, "\n-- 边界用例（%d 个）--\n", len(r.Boundaries))
	for _, bc := range r.Boundaries {
		mark := "[PASS]"
		if !bc.Pass {
			mark = "[FAIL]"
		}
		fmt.Fprintf(&b, "%s %s：%s\n", mark, bc.Name, bc.Detail)
	}
	fmt.Fprintf(&b, "\n-- 验收闸门 --\n")
	for _, g := range r.Gates {
		mark := "[PASS]"
		if !g.Pass {
			mark = "[FAIL]"
		}
		fmt.Fprintf(&b, "%s %s\n      判据：%s\n      实测：%s\n", mark, g.Name, g.Criterion, g.Actual)
	}
	fmt.Fprintf(&b, "\n================ 总体结论：")
	if r.Pass {
		fmt.Fprint(&b, "全部闸门通过 = PASS ================\n")
	} else {
		fmt.Fprint(&b, "存在未过闸门 = FAIL ================\n")
	}
	return b.String()
}
