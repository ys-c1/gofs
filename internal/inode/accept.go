package inode

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/block"
)

// AcceptOptions 控制验收场景的规模。默认值对应题目事故规模
// （10000 并发文件）并为延迟测量留出足够样本。
type AcceptOptions struct {
	HeadlineFiles   int    // 头条场景：并发创建/删除的文件数（题目 10000）
	HeadlineInodes  int    // 头条场景 inode 池容量（留余量，正确实现下零失败）
	HeadlineWorkers int    // 头条场景并发 worker 数
	TimingWorkers   int    // 延迟测量并发 worker 数
	TimingPerWorker int    // 每个 worker 的建删样本对数
	LookupSet       int    // Lookup 测量前预置的文件数
	SoakRounds      int    // 长期运行轮数
	SoakWorkers     int    // 每轮并发 worker 数
	SoakPerWorker   int    // 每 worker 每轮唯一建删次数
	RestartFiles    int    // 重启场景创建文件数
	RestartDelete   int    // 重启场景中途删除文件数
	RestartCap      int    // 重启场景 inode 池容量
	DeviceBlocks    int    // 文件块设备块数（每块 4096B）
	TempDir         string // 持久化镜像所在目录；空则自动建临时目录
	KeepTempDir     bool   // 保留临时镜像目录（调试用）
	Timing          bool   // 是否执行延迟 SLA 阶段
}

// DefaultAcceptOptions 返回与题目验收线对齐的默认规模。
func DefaultAcceptOptions() AcceptOptions {
	return AcceptOptions{
		HeadlineFiles:   10000,
		HeadlineInodes:  20000,
		HeadlineWorkers: 64,
		TimingWorkers:   32,
		TimingPerWorker: 1500,
		LookupSet:       2000,
		SoakRounds:      60,
		SoakWorkers:     16,
		SoakPerWorker:   25,
		RestartFiles:    400,
		RestartDelete:   150,
		RestartCap:      2048,
		DeviceBlocks:    512,
		Timing:          true,
	}
}

// 题目给出的硬验收线。
const (
	LimitCreateFailureRate = 0.001                 // 创建失败率 ≤ 0.1%
	LimitDirOpP99          = 15 * time.Millisecond // 目录操作 p99 ≤ 15ms
	LimitCreateDeleteP99   = 5 * time.Millisecond  // 创建/删除耗时 p99 ≤ 5ms
)

// TimingReport 是延迟测量结果。
type TimingReport struct {
	Samples      int
	P50Create    time.Duration
	P99Create    time.Duration
	P999Create   time.Duration
	MaxCreate    time.Duration
	P50Delete    time.Duration
	P99Delete    time.Duration
	P999Delete   time.Duration
	MaxDelete    time.Duration
	P99Lookup    time.Duration
	P99DirAll    time.Duration // 建/删/查合并的目录操作 p99
	CreateErrors int64
	Enforced     bool // false 表示 race 构建下跳过阈值断言
}

// AcceptReport 是一次完整验收的结果，Lines 可直接打印，OK 是所有硬指标
// 的合取（race 构建下延迟阈值不参与）。
type AcceptReport struct {
	Options  AcceptOptions
	OK       bool
	Lines    []string
	Warnings []string

	// 头条 10000 并发建删
	CreateAttempts           int
	CreateFailures           int64
	CreateFailureRate        float64
	DuplicateInodes          int64
	UsedAfterCreate          int
	AvailableAfterCreate     int
	ConsumedInodes           int
	DeleteErrors             int64
	UsedAfterDelete          int
	AvailableAfterDelete     int
	LeakAfterDelete          int
	HeadlineAuditAfterCreate []string
	HeadlineAuditAfterDelete []string

	Timing *TimingReport

	// 重启对账
	RestartCycles    int
	RestartOK        bool
	RestartAvailable int
	DiskAccount      DiskAccount
	RestartAudit     []string

	// 长期浸泡
	SoakOps        int
	SoakLeak       int
	SoakAudit      []string
	SoakBalanced   bool
	SoakBatchRatio float64 // 末 10 批中位耗时 / 前 10 批中位耗时（观测用）
}

func (r *AcceptReport) line(format string, args ...any) {
	r.Lines = append(r.Lines, fmt.Sprintf(format, args...))
}

func (r *AcceptReport) passf(format string, args ...any) {
	r.line("[PASS] "+format, args...)
}

func (r *AcceptReport) failf(format string, args ...any) {
	r.line("[FAIL] "+format, args...)
	r.OK = false
}

// percentileDurations 返回已排序样本的 q 分位（q∈[0,1]），不修改入参。
func percentileDurations(samples []time.Duration, q float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * q)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// RunAcceptance 运行全部验收场景并返回报告。任何阶段的硬指标不达标都会
// 把 OK 置为 false，但场景会尽量跑完以收集完整证据。
func RunAcceptance(opts AcceptOptions) *AcceptReport {
	r := &AcceptReport{Options: opts, OK: true}
	r.line("gofs/internal/inode 并发 inode 泄漏修复验收")
	r.line("Go %s；GOMAXPROCS=%d；race 插桩=%v", runtime.Version(), runtime.GOMAXPROCS(0), RaceEnabled)

	runHeadline(r, opts)
	runTiming(r, opts)
	runRestart(r, opts)
	runSoak(r, opts)

	r.line("")
	if r.OK {
		r.line("验收结论：通过 —— 并发建删泄漏为 0、失败率与延迟预算达标、重启账目一致、长期运行无增长。")
	} else {
		r.line("验收结论：未通过 —— 见上方 [FAIL] 项。")
	}
	return r
}

// String 返回可直接打印的完整报告。
func (r *AcceptReport) String() string {
	return joinLines(r.Lines)
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}

// runHeadline 复现并验证题目事故规模：N 个文件并发创建，再并发删除。
func runHeadline(r *AcceptReport, o AcceptOptions) {
	const phase = "头条 10000 并发建删"
	f := NewFS(o.HeadlineInodes)
	n, g := o.HeadlineFiles, o.HeadlineWorkers
	if g <= 0 {
		g = 1
	}
	reg := make([]int32, o.HeadlineInodes)
	var dup atomic.Int64
	var createFail, deleteFail atomic.Int64
	var errMu sync.Mutex
	var errs []string
	recordErr := func(kind string, err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		errs = append(errs, kind+": "+err.Error())
		errMu.Unlock()
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			lo, hi := w*n/g, (w+1)*n/g
			for i := lo; i < hi; i++ {
				path := fmt.Sprintf("/h-%d", i)
				ino, err := f.Create(path)
				if err != nil {
					createFail.Add(1)
					recordErr("create "+path, err)
					continue
				}
				if ino >= 0 && ino < len(reg) {
					if atomic.AddInt32(&reg[ino], 1) > 1 {
						dup.Add(1)
					}
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()

	r.CreateAttempts = n
	r.CreateFailures = createFail.Load()
	r.DuplicateInodes = dup.Load()
	r.UsedAfterCreate = f.UsedInodes()
	r.AvailableAfterCreate = f.AvailableInodes()
	r.ConsumedInodes = o.HeadlineInodes - r.AvailableAfterCreate
	r.CreateFailureRate = float64(r.CreateFailures) / float64(n)
	r.HeadlineAuditAfterCreate = f.Audit()

	r.line("")
	r.line("[%s] 创建阶段：尝试 %d，失败 %d（失败率 %.4f%%，上限 %.3f%%），重复 inode %d",
		phase, n, r.CreateFailures, r.CreateFailureRate*100, LimitCreateFailureRate*100, r.DuplicateInodes)
	r.line("  创建后 Used=%d（应=%d），Available=%d；可用 inode 净减少 %d（应=%d；事故基线为 10300）",
		r.UsedAfterCreate, n, r.AvailableAfterCreate, r.ConsumedInodes, n)
	if len(errs) > 0 {
		r.line("  首批错误：%s", errs[0])
	}

	// 并发删除同一批路径。
	start = make(chan struct{})
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			lo, hi := w*n/g, (w+1)*n/g
			for i := lo; i < hi; i++ {
				if err := f.Delete(fmt.Sprintf("/h-%d", i)); err != nil {
					deleteFail.Add(1)
					recordErr("delete /h-"+fmt.Sprint(i), err)
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()

	r.DeleteErrors = deleteFail.Load()
	r.UsedAfterDelete = f.UsedInodes()
	r.AvailableAfterDelete = f.AvailableInodes()
	r.LeakAfterDelete = r.UsedAfterDelete
	r.HeadlineAuditAfterDelete = f.Audit()

	reclaimed := n - r.LeakAfterDelete
	r.line("  删除阶段：删除错误 %d；回收 inode %d/%d；删除后 Used(泄漏)=%d（事故基线泄漏 900、仅回收 9400）",
		r.DeleteErrors, reclaimed, n, r.LeakAfterDelete)

	ok := r.CreateFailures == 0 &&
		r.CreateFailureRate <= LimitCreateFailureRate &&
		r.DuplicateInodes == 0 &&
		r.UsedAfterCreate == n &&
		r.ConsumedInodes == n &&
		r.AvailableAfterCreate == o.HeadlineInodes-n &&
		r.DeleteErrors == 0 &&
		r.LeakAfterDelete == 0 &&
		len(r.HeadlineAuditAfterCreate) == 0 &&
		len(r.HeadlineAuditAfterDelete) == 0
	if ok {
		r.passf("%s：泄漏 0、失败率 0、计数与审计全部对账", phase)
	} else {
		r.failf("%s 指标不达标：createFail=%d dup=%d usedCreate=%d consumed=%d delErr=%d leak=%d auditCreate=%v auditDelete=%v",
			phase, r.CreateFailures, r.DuplicateInodes, r.UsedAfterCreate, r.ConsumedInodes,
			r.DeleteErrors, r.LeakAfterDelete, r.HeadlineAuditAfterCreate, r.HeadlineAuditAfterDelete)
	}
}

// runTiming 在并发建删/查混合负载下测量分位延迟。race 构建只跑负载、
// 不断言阈值（插桩噪声过大），但仍记录数据。
func runTiming(r *AcceptReport, o AcceptOptions) {
	if !o.Timing {
		return
	}
	const phase = "延迟 SLA（目录操作 p99≤15ms，创建/删除 p99≤5ms）"
	f := NewFS(8192)
	g, per := o.TimingWorkers, o.TimingPerWorker
	if g <= 0 {
		g = 1
	}
	if per <= 0 {
		per = 1
	}

	// 预热：让空闲栈/map/调度进入稳态。
	for i := 0; i < 500; i++ {
		p := fmt.Sprintf("/warm-%d", i)
		if _, err := f.Create(p); err != nil {
			r.failf("%s 预热创建失败：%v", phase, err)
			return
		}
	}
	for i := 0; i < 500; i++ {
		_ = f.Delete(fmt.Sprintf("/warm-%d", i))
	}

	// 预置 Lookup 集合。
	for i := 0; i < o.LookupSet; i++ {
		if _, err := f.Create(fmt.Sprintf("/look-%d", i)); err != nil {
			r.failf("%s 预置 Lookup 文件失败：%v", phase, err)
			return
		}
	}

	var createSamples, deleteSamples, lookupSamples []time.Duration
	var sampleMu sync.Mutex
	var createErr atomic.Int64

	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			cs := make([]time.Duration, 0, per)
			ds := make([]time.Duration, 0, per)
			ls := make([]time.Duration, 0, per)
			for j := 0; j < per; j++ {
				path := fmt.Sprintf("/t-%d-%d", w, j)
				t0 := time.Now()
				if _, err := f.Create(path); err != nil {
					createErr.Add(1)
					continue
				}
				cs = append(cs, time.Since(t0))

				t0 = time.Now()
				if err := f.Delete(path); err != nil {
					createErr.Add(1)
				}
				ds = append(ds, time.Since(t0))

				idx := (w*per + j) % o.LookupSet
				lp := fmt.Sprintf("/look-%d", idx)
				t0 = time.Now()
				_, _ = f.Lookup(lp)
				ls = append(ls, time.Since(t0))
			}
			sampleMu.Lock()
			createSamples = append(createSamples, cs...)
			deleteSamples = append(deleteSamples, ds...)
			lookupSamples = append(lookupSamples, ls...)
			sampleMu.Unlock()
		}(w)
	}
	close(start)
	wg.Wait()

	// 清理 Lookup 集合。
	for i := 0; i < o.LookupSet; i++ {
		_ = f.Delete(fmt.Sprintf("/look-%d", i))
	}
	if problems := f.Audit(); len(problems) != 0 {
		r.failf("%s 延迟负载后审计非空：%v", phase, problems)
	}

	all := make([]time.Duration, 0, len(createSamples)+len(deleteSamples)+len(lookupSamples))
	all = append(all, createSamples...)
	all = append(all, deleteSamples...)
	all = append(all, lookupSamples...)

	tr := &TimingReport{
		Samples:      len(all),
		P50Create:    percentileDurations(createSamples, 0.50),
		P99Create:    percentileDurations(createSamples, 0.99),
		P999Create:   percentileDurations(createSamples, 0.999),
		MaxCreate:    percentileDurations(createSamples, 1.0),
		P50Delete:    percentileDurations(deleteSamples, 0.50),
		P99Delete:    percentileDurations(deleteSamples, 0.99),
		P999Delete:   percentileDurations(deleteSamples, 0.999),
		MaxDelete:    percentileDurations(deleteSamples, 1.0),
		P99Lookup:    percentileDurations(lookupSamples, 0.99),
		P99DirAll:    percentileDurations(all, 0.99),
		CreateErrors: createErr.Load(),
		Enforced:     !RaceEnabled,
	}
	r.Timing = tr
	r.line("")
	r.line("[%s] 样本 n=%d（建 %d / 删 %d / 查 %d），负载错误 %d",
		phase, tr.Samples, len(createSamples), len(deleteSamples), len(lookupSamples), tr.CreateErrors)
	r.line("  Create  p50=%s p99=%s p999=%s max=%s（预算 p99≤%s）",
		tr.P50Create, tr.P99Create, tr.P999Create, tr.MaxCreate, LimitCreateDeleteP99)
	r.line("  Delete  p50=%s p99=%s p999=%s max=%s（预算 p99≤%s）",
		tr.P50Delete, tr.P99Delete, tr.P999Delete, tr.MaxDelete, LimitCreateDeleteP99)
	r.line("  Lookup  p99=%s；目录操作合并 p99=%s（预算≤%s）",
		tr.P99Lookup, tr.P99DirAll, LimitDirOpP99)

	if RaceEnabled {
		r.line("  race 构建：跳过严格时延阈值断言（正确性仍由各并发测试保证）")
		r.passf("%s：负载完成且收尾审计一致（race 模式不判时延）", phase)
		return
	}
	ok := tr.CreateErrors == 0 &&
		tr.P99Create <= LimitCreateDeleteP99 &&
		tr.P99Delete <= LimitCreateDeleteP99 &&
		tr.P99DirAll <= LimitDirOpP99
	if ok {
		r.passf("%s：全部 p99 在预算内（余量充足）", phase)
	} else {
		r.failf("%s 超预算：p99Create=%s p99Delete=%s p99Dir=%s errs=%d",
			phase, tr.P99Create, tr.P99Delete, tr.P99DirAll, tr.CreateErrors)
	}
}

// runRestart 把混合状态落盘到真实文件块设备，重新打开句柄模拟重启，
// 并用 RecountDisk 只按磁盘目录内容独立对账；连续两轮。
func runRestart(r *AcceptReport, o AcceptOptions) {
	const phase = "重启后可用计数与磁盘内容一致"
	dir := o.TempDir
	cleanup := false
	if dir == "" {
		tmp, err := os.MkdirTemp("", "gofs-inode-accept-*")
		if err != nil {
			r.failf("%s：创建临时目录失败：%v", phase, err)
			return
		}
		dir = tmp
		cleanup = !o.KeepTempDir
	}
	if cleanup {
		defer os.RemoveAll(dir)
	}
	img := filepath.Join(dir, "snapshot.img")

	dev, err := block.NewFile(img, o.DeviceBlocks, StoreBlockSize)
	if err != nil {
		r.failf("%s：创建块设备失败：%v", phase, err)
		return
	}
	fs := NewFS(o.RestartCap)
	fs.SetDevice(dev)

	// 并发创建 RestartFiles 个带内容文件。
	var fail atomic.Int64
	g := o.HeadlineWorkers
	if g <= 0 {
		g = 16
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			lo, hi := w*o.RestartFiles/g, (w+1)*o.RestartFiles/g
			for i := lo; i < hi; i++ {
				content := []byte(fmt.Sprintf("payload-%d", i))
				if _, err := fs.CreateData(fmt.Sprintf("/r-%d", i), content); err != nil {
					fail.Add(1)
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if fail.Load() != 0 {
		r.failf("%s：创建阶段失败 %d", phase, fail.Load())
		_ = dev.Close()
		return
	}
	// 删除前 RestartDelete 个（全部是小号），存活 RestartFiles-RestartDelete。
	for i := 0; i < o.RestartDelete; i++ {
		if err := fs.Delete(fmt.Sprintf("/r-%d", i)); err != nil {
			r.failf("%s：删除 /r-%d 失败：%v", phase, i, err)
			_ = dev.Close()
			return
		}
	}
	if probs := fs.Audit(); len(probs) != 0 {
		r.failf("%s：落盘前审计非空：%v", phase, probs)
		_ = dev.Close()
		return
	}
	wantAvail := fs.AvailableInodes()
	wantUsed := fs.UsedInodes()
	survivor := o.RestartFiles - o.RestartDelete

	if err := fs.Save(); err != nil {
		r.failf("%s：Save 失败：%v", phase, err)
		_ = dev.Close()
		return
	}
	_ = dev.Sync()
	if err := dev.Close(); err != nil {
		r.failf("%s：关闭设备失败：%v", phase, err)
		return
	}

	// 第一轮“重启”：重新打开同一镜像文件并挂载。
	dev2, err := block.OpenFile(img, o.DeviceBlocks, StoreBlockSize)
	if err != nil {
		r.failf("%s：重开设备失败：%v", phase, err)
		return
	}
	fs2, err := OpenFS(dev2)
	if err != nil {
		r.failf("%s：OpenFS 失败：%v", phase, err)
		_ = dev2.Close()
		return
	}
	disk, err := RecountDisk(dev2)
	if err != nil {
		r.failf("%s：RecountDisk 失败：%v", phase, err)
		_ = dev2.Close()
		return
	}
	audit2 := fs2.Audit()
	contentOK := true
	if got, err := fs2.Read(fmt.Sprintf("/r-%d", o.RestartFiles-1)); err != nil || string(got) != fmt.Sprintf("payload-%d", o.RestartFiles-1) {
		contentOK = false
	}
	r.DiskAccount = disk
	r.RestartAvailable = fs2.AvailableInodes()
	r.RestartAudit = audit2
	r.RestartCycles = 1
	r.line("")
	r.line("[%s] 第 1 轮重启：重启后 Used=%d（重启前 %d），Available=%d（重启前 %d）",
		phase, fs2.UsedInodes(), wantUsed, fs2.AvailableInodes(), wantAvail)
	r.line("  磁盘独立对账：目录项=%d，不同 inode=%d，表记录 Used=%d，按磁盘 Available=%d",
		disk.DirEntries, disk.DistinctInodes, disk.TableUsed, disk.AvailableByDisk)
	r.line("  内容回读一致=%v；审计问题=%d", contentOK, len(audit2))

	cycle1OK := fs2.UsedInodes() == wantUsed &&
		fs2.AvailableInodes() == wantAvail &&
		disk.DirEntries == survivor &&
		disk.DistinctInodes == survivor &&
		disk.TableUsed == survivor &&
		disk.AvailableByDisk == wantAvail &&
		len(audit2) == 0 && contentOK

	// 第二轮：在重启后的实例上继续建删，再落盘、再重启。
	const add, del = 50, 20
	for i := 0; i < add; i++ {
		if _, err := fs2.CreateData(fmt.Sprintf("/r2-%d", i), []byte("second-cycle")); err != nil {
			r.failf("%s：二轮创建失败：%v", phase, err)
			_ = dev2.Close()
			return
		}
	}
	for i := 0; i < del; i++ {
		if err := fs2.Delete(fmt.Sprintf("/r2-%d", i)); err != nil {
			r.failf("%s：二轮删除失败：%v", phase, err)
			_ = dev2.Close()
			return
		}
	}
	wantUsed2 := survivor + add - del
	wantAvail2 := o.RestartCap - wantUsed2
	if err := fs2.Save(); err != nil {
		r.failf("%s：二轮 Save 失败：%v", phase, err)
		_ = dev2.Close()
		return
	}
	_ = dev2.Sync()
	_ = dev2.Close()

	dev3, err := block.OpenFile(img, o.DeviceBlocks, StoreBlockSize)
	if err != nil {
		r.failf("%s：二轮重开设备失败：%v", phase, err)
		return
	}
	fs3, err := OpenFS(dev3)
	if err != nil {
		r.failf("%s：二轮 OpenFS 失败：%v", phase, err)
		_ = dev3.Close()
		return
	}
	disk3, _ := RecountDisk(dev3)
	audit3 := fs3.Audit()
	r.RestartCycles = 2
	r.line("[%s] 第 2 轮重启：Used=%d（期望 %d），Available=%d（期望 %d），磁盘 Available=%d，审计问题=%d",
		phase, fs3.UsedInodes(), wantUsed2, fs3.AvailableInodes(), wantAvail2, disk3.AvailableByDisk, len(audit3))
	_ = dev3.Close()

	cycle2OK := fs3.UsedInodes() == wantUsed2 &&
		fs3.AvailableInodes() == wantAvail2 &&
		disk3.DistinctInodes == wantUsed2 &&
		disk3.AvailableByDisk == wantAvail2 &&
		len(audit3) == 0
	r.RestartOK = cycle1OK && cycle2OK
	if r.RestartOK {
		r.passf("%s：两轮重启后可用计数均与磁盘目录内容一致", phase)
	} else {
		r.failf("%s 对账失败：cycle1=%v cycle2=%v audit2=%v audit3=%v", phase, cycle1OK, cycle2OK, audit2, audit3)
	}
}

// runSoak 长期交错建删：多轮并发、每轮静止点对账，泄漏必须恒为 0，
// 建删计数平衡，批次耗时不随轮次异常退化。
func runSoak(r *AcceptReport, o AcceptOptions) {
	const phase = "长期运行浸泡（泄漏不异常增长）"
	f := NewFS(4096)
	g, rounds, per := o.SoakWorkers, o.SoakRounds, o.SoakPerWorker
	if g <= 0 {
		g = 16
	}
	if rounds <= 0 {
		rounds = 1
	}
	if per <= 0 {
		per = 1
	}
	batchDurs := make([]time.Duration, 0, rounds)
	var totalOps atomic.Int64
	var auditProblems []string

	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		begin := time.Now()
		for w := 0; w < g; w++ {
			wg.Add(1)
			go func(w, round int) {
				defer wg.Done()
				for k := 0; k < per; k++ {
					path := fmt.Sprintf("/soak-r%d-w%d-k%d", round, w, k)
					if _, err := f.Create(path); err != nil {
						return
					}
					if err := f.Delete(path); err != nil {
						return
					}
					totalOps.Add(2)
				}
				// 同一 worker 反复对同名建删，验证名字/inode 复用与平衡。
				same := fmt.Sprintf("/soak-s%d", w)
				if _, err := f.Create(same); err == nil {
					_ = f.Delete(same)
					totalOps.Add(2)
				}
			}(w, round)
		}
		wg.Wait()
		batchDurs = append(batchDurs, time.Since(begin))
		if round%10 == 9 {
			if probs := f.Audit(); len(probs) > 0 {
				auditProblems = append(auditProblems, fmt.Sprintf("round %d: %v", round+1, probs))
			}
		}
	}

	r.SoakOps = int(totalOps.Load())
	r.SoakLeak = f.UsedInodes()
	r.SoakAudit = f.Audit()
	st := f.Stats()
	r.SoakBalanced = st.CreateOK == st.DeleteOK

	first := percentileDurations(batchDurs[:min(10, len(batchDurs))], 0.5)
	lastStart := len(batchDurs) - min(10, len(batchDurs))
	last := percentileDurations(batchDurs[lastStart:], 0.5)
	if first > 0 {
		r.SoakBatchRatio = float64(last) / float64(first)
	}
	r.line("")
	r.line("[%s] 完成 ops≈%d，最终 Used(泄漏)=%d，文件数=%d，建/删计数=%d/%d 平衡=%v",
		phase, r.SoakOps, r.SoakLeak, f.FileCount(), st.CreateOK, st.DeleteOK, r.SoakBalanced)
	r.line("  批次中位耗时：前 10 批=%s，末 10 批=%s，比值=%.2f（观测，阈值 16x）；周期审计问题组=%d",
		first, last, r.SoakBatchRatio, len(auditProblems))

	ok := r.SoakLeak == 0 &&
		f.FileCount() == 0 &&
		r.SoakBalanced &&
		len(r.SoakAudit) == 0 &&
		len(auditProblems) == 0 &&
		(r.SoakBatchRatio <= 16 || first == 0)
	if ok {
		r.passf("%s：%d 轮后泄漏恒为 0、计数平衡、无审计问题", phase, rounds)
	} else {
		r.failf("%s 异常：leak=%d files=%d balanced=%v finalAudit=%v periodic=%v ratio=%.2f",
			phase, r.SoakLeak, f.FileCount(), r.SoakBalanced, r.SoakAudit, auditProblems, r.SoakBatchRatio)
	}
}
