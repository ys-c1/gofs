// Command auditcheck 是 internal/audit 的验收工具：按题面六项硬性要求
// （断点 0、回溯缺失 0、写入 ≤1ms、占用 ≤2GB、并发计数与内容一致、
// 长期运行不退化）跑一轮真实负载并输出实测数字，任一闸门失败则退出码 1。
//
// 常用方式：
//
//	go run ./cmd/auditcheck                 # 默认 20 万并发 + 重开 + 延迟探测
//	go run ./cmd/auditcheck --json artifacts/audit-acceptance.json
//	go run ./cmd/auditcheck --soak-ops=1560000 --soak-kind-bytes=4090 \
//	    --dir=$HOME/auditcheck-soak --cleanup   # 把原始日志量推到约 6GB 的规模压测
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/audit"
)

type config struct {
	Dir           string `json:"dir"`
	Ops           int    `json:"ops"`
	Workers       int    `json:"workers"`
	Inodes        int    `json:"inodes"`
	Kinds         int    `json:"kinds"`
	KindBytes     int    `json:"kindBytes"`
	SegmentMB     int    `json:"segmentMb"`
	MaxBytes      int64  `json:"maxBytes"`
	ProbeN        int    `json:"probeN"`
	JSONPath      string `json:"jsonPath,omitempty"`
	Cleanup       bool   `json:"cleanup"`
	SoakOps       int    `json:"soakOps"`
	SoakKindBytes int    `json:"soakKindBytes"`
}

type latencyStats struct {
	Count  int   `json:"count"`
	MeanNS int64 `json:"meanNs"`
	P50NS  int64 `json:"p50Ns"`
	P95NS  int64 `json:"p95Ns"`
	P99NS  int64 `json:"p99Ns"`
	MaxNS  int64 `json:"maxNs"`
}

func summarize(ns []int64) latencyStats {
	cp := append([]int64(nil), ns...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	var sum int64
	for _, v := range ns {
		sum += v
	}
	st := latencyStats{Count: len(ns), MaxNS: cp[len(cp)-1]}
	if len(ns) > 0 {
		st.MeanNS = sum / int64(len(ns))
		st.P50NS = cp[int(float64(len(cp)-1)*0.50)]
		st.P95NS = cp[int(float64(len(cp)-1)*0.95)]
		st.P99NS = cp[int(float64(len(cp)-1)*0.99)]
	}
	return st
}

func (s latencyStats) line() string {
	return fmt.Sprintf("n=%d mean=%s p50=%s p95=%s p99=%s max=%s",
		s.Count, time.Duration(s.MeanNS), time.Duration(s.P50NS),
		time.Duration(s.P95NS), time.Duration(s.P99NS), time.Duration(s.MaxNS))
}

// Gate 是一项验收闸门的结果。
type Gate struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Pass     bool   `json:"pass"`
	Evidence string `json:"evidence"`
	Limit    string `json:"limit"`
}

type soakResult struct {
	Ops          int          `json:"ops"`
	KindBytes    int          `json:"kindBytes"`
	WrittenBytes int64        `json:"writtenBytes"`
	DiskBytes    int64        `json:"diskBytes"`
	Compression  float64      `json:"compressionRatio"`
	Latency      latencyStats `json:"latency"`
	Contiguous   bool         `json:"contiguous"`
}

type report struct {
	Tool        string         `json:"tool"`
	GeneratedAt string         `json:"generatedAt"`
	Host        map[string]any `json:"host"`
	Config      config         `json:"config"`
	Concurrent  latencyStats   `json:"concurrentWriteLatency"`
	Probe       latencyStats   `json:"postGrowthProbeLatency"`
	EarlyProbe  latencyStats   `json:"earlyProbeLatency"`
	LateProbe   latencyStats   `json:"lateProbeLatency"`
	Main        map[string]any `json:"mainMetrics"`
	Soak        *soakResult    `json:"soak,omitempty"`
	Gates       []Gate         `json:"gates"`
	Pass        bool           `json:"pass"`
	Dir         string         `json:"dir"`
}

func main() {
	fs := flag.NewFlagSet("auditcheck", flag.ContinueOnError)
	c := config{}
	defaultDir := func() string {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = os.TempDir()
		}
		return filepath.Join(home, "auditcheck-runs", time.Now().Format("20060102-150405"))
	}()
	fs.StringVar(&c.Dir, "dir", defaultDir, "日志目录（默认 ~/auditcheck-runs/<时间戳>）")
	fs.IntVar(&c.Ops, "ops", 200000, "并发阶段总写入条数")
	fs.IntVar(&c.Workers, "workers", 16, "并发 goroutine 数")
	fs.IntVar(&c.Inodes, "inodes", 64, "inode 编号空间大小")
	fs.IntVar(&c.Kinds, "kinds", 24, "Kind 模板数量")
	fs.IntVar(&c.KindBytes, "kind-bytes", 0, "每条 Kind 填充字节数（0=短 Kind）")
	fs.IntVar(&c.SegmentMB, "segment-mb", 1, "段轮转阈值（MiB）")
	var maxGB float64
	fs.Float64Var(&maxGB, "max-gb", 2.0, "日志目录占用上限（GiB）")
	fs.IntVar(&c.ProbeN, "probe", 20000, "日志增长后顺序延迟探测条数")
	fs.StringVar(&c.JSONPath, "json", "", "把结果写入指定 JSON 文件")
	fs.BoolVar(&c.Cleanup, "cleanup", false, "结束后删除日志目录")
	fs.IntVar(&c.SoakOps, "soak-ops", 0, "可选规模压测条数（0=跳过）")
	fs.IntVar(&c.SoakKindBytes, "soak-kind-bytes", 4096, "规模压测每条 Kind 字节数")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	c.MaxBytes = int64(maxGB * float64(1<<30))

	rep, err := run(c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "auditcheck 运行失败:", err)
		os.Exit(1)
	}
	printReport(rep)
	if c.JSONPath != "" {
		if err := writeJSON(c.JSONPath, rep); err != nil {
			fmt.Fprintln(os.Stderr, "写 JSON 失败:", err)
			os.Exit(1)
		}
		fmt.Printf("\nJSON 结果已写入 %s\n", c.JSONPath)
	}
	if c.Cleanup {
		if err := os.RemoveAll(c.Dir); err != nil {
			fmt.Fprintln(os.Stderr, "清理目录失败:", err)
		}
	}
	if !rep.Pass {
		os.Exit(1)
	}
}

func run(c config) (*report, error) {
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return nil, err
	}
	rep := &report{
		Tool:        "gofs/internal/audit auditcheck",
		GeneratedAt: time.Now().Format(time.RFC3339),
		Host: map[string]any{
			"goVersion": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH,
			"numCPU": runtime.NumCPU(),
		},
		Config: c,
		Dir:    c.Dir,
	}
	opts := []audit.Option{
		audit.WithSegmentBytes(int64(c.SegmentMB) << 20),
		audit.WithMaxBytes(c.MaxBytes),
	}

	// Kind 模板：确定性、可复现；KindBytes>0 时用填充字节放大单条体积。
	templates := make([]string, c.Kinds)
	for k := range templates {
		s := fmt.Sprintf("audit-kind-%02d", k%c.Kinds)
		if c.KindBytes > len(s) {
			s = s + strings.Repeat("x", c.KindBytes-len(s))
		}
		templates[k] = s
	}

	// ---------- 阶段 1：并发写入 ----------
	l, err := audit.Open(c.Dir, opts...)
	if err != nil {
		return nil, fmt.Errorf("打开日志失败: %w", err)
	}
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		got       = make([]audit.Op, 0, c.Ops)
		latAll    []int64
		wantCount = make([]int64, c.Inodes+1)
		writeErrs int64
	)
	per := c.Ops / c.Workers
	startWall := time.Now()
	for w := 0; w < c.Workers; w++ {
		n := per
		if w == c.Workers-1 {
			n = c.Ops - per*(c.Workers-1)
		}
		wg.Add(1)
		go func(w, n int) {
			defer wg.Done()
			localOps := make([]audit.Op, 0, n)
			localLat := make([]int64, 0, n)
			for i := 0; i < n; i++ {
				ino := i%c.Inodes + 1
				kind := templates[(w+i)%len(templates)]
				t0 := time.Now()
				op, err := l.Record(ino, kind)
				localLat = append(localLat, int64(time.Since(t0)))
				if err != nil {
					atomic.AddInt64(&writeErrs, 1)
					continue
				}
				localOps = append(localOps, op)
				atomic.AddInt64(&wantCount[ino], 1)
			}
			mu.Lock()
			got = append(got, localOps...)
			latAll = append(latAll, localLat...)
			mu.Unlock()
		}(w, n)
	}
	wg.Wait()
	concurrentWall := time.Since(startWall)
	rep.Concurrent = summarize(latAll)
	rawAfterPhase1 := l.WrittenBytes()

	gaps1, missing1 := l.Check()
	missingSeq1 := l.Missing()
	wantBySeq := make(map[int]audit.Op, len(got))
	dupSeq := 0
	for _, o := range got {
		if _, exists := wantBySeq[o.Seq]; exists {
			dupSeq++
		}
		wantBySeq[o.Seq] = o
	}
	contentMismatch := 0
	notFound := 0
	for _, o := range got {
		gotOp, ok := l.BySeq(o.Seq)
		if !ok {
			notFound++
			continue
		}
		if gotOp != o {
			contentMismatch++
		}
	}
	countMismatch := 0
	counts := l.Counts()
	for ino := 1; ino <= c.Inodes; ino++ {
		if int64(counts[ino]) != atomic.LoadInt64(&wantCount[ino]) {
			countMismatch++
		}
	}
	traceBad := 0
	for ino := 1; ino <= c.Inodes; ino++ {
		want := atomic.LoadInt64(&wantCount[ino])
		if want == 0 {
			continue
		}
		tr := l.Trace(ino)
		if int64(len(tr)) != want {
			traceBad++
			continue
		}
		for _, o := range tr {
			if _, ok := l.BySeq(o.Seq); !ok {
				traceBad++
				break
			}
		}
	}
	segmentsAfterWrite := l.Segments()
	if err := l.Close(); err != nil {
		return nil, fmt.Errorf("关闭阶段 1 日志失败: %w", err)
	}

	// ---------- 阶段 2：关闭重开，全量回溯 ----------
	l2, err := audit.Open(c.Dir, opts...)
	if err != nil {
		return nil, fmt.Errorf("重开日志失败: %w", err)
	}
	reopenLen := l2.Len()
	gaps2, missing2 := l2.Check()
	reopenMismatch := 0
	for _, o := range got {
		gotOp, ok := l2.BySeq(o.Seq)
		if !ok || gotOp != o {
			reopenMismatch++
		}
	}
	reopenCountMismatch := 0
	counts2 := l2.Counts()
	for ino := 1; ino <= c.Inodes; ino++ {
		if int64(counts2[ino]) != atomic.LoadInt64(&wantCount[ino]) {
			reopenCountMismatch++
		}
	}

	// ---------- 阶段 3：日志增长后的顺序延迟探测（跨段/轮转） ----------
	probeNS := make([]int64, 0, c.ProbeN)
	for i := 0; i < c.ProbeN; i++ {
		t0 := time.Now()
		if _, err := l2.Record(c.Inodes+1, "latency-probe"); err != nil {
			return nil, fmt.Errorf("延迟探测写入失败: %w", err)
		}
		probeNS = append(probeNS, int64(time.Since(t0)))
	}
	rep.Probe = summarize(probeNS)
	split := c.ProbeN / 10
	rep.EarlyProbe = summarize(probeNS[:split])
	rep.LateProbe = summarize(probeNS[c.ProbeN-split:])
	rawProbe := l2.WrittenBytes()
	segmentsAfterProbe := l2.Segments()
	if err := l2.Close(); err != nil {
		return nil, fmt.Errorf("关闭阶段 3 日志失败: %w", err)
	}

	// ---------- 阶段 4：第三次打开，核对续写序号与最终占用 ----------
	l3, err := audit.Open(c.Dir, opts...)
	if err != nil {
		return nil, fmt.Errorf("第三次打开失败: %w", err)
	}
	finalLen := l3.Len()
	gaps3, missing3 := l3.Check()
	lastSeq := c.Ops + c.ProbeN
	lastOp, lastOK := l3.BySeq(lastSeq)
	segmentsFinal := l3.Segments()
	diskMain := l3.DiskUsage()
	if err := l3.Close(); err != nil {
		return nil, fmt.Errorf("关闭最终日志失败: %w", err)
	}
	rawMain := rawAfterPhase1 + rawProbe
	ratioMain := 0.0
	if diskMain > 0 {
		ratioMain = float64(rawMain) / float64(diskMain)
	}

	rep.Main = map[string]any{
		"ops":                 c.Ops,
		"workers":             c.Workers,
		"concurrentWall":      concurrentWall.String(),
		"uniqueSeq":           len(wantBySeq),
		"duplicateSeq":        dupSeq,
		"writeErrors":         writeErrs,
		"gapsPhase1":          gaps1,
		"missingPhase1":       missing1,
		"missingSeqListLen":   len(missingSeq1),
		"contentMismatch":     contentMismatch,
		"notFound":            notFound,
		"countMismatchInodes": countMismatch,
		"traceBadInodes":      traceBad,
		"reopenLen":           reopenLen,
		"reopenGaps":          gaps2,
		"reopenMissing":       missing2,
		"reopenMismatch":      reopenMismatch,
		"reopenCountMismatch": reopenCountMismatch,
		"finalLen":            finalLen,
		"finalGaps":           gaps3,
		"finalMissing":        missing3,
		"lastSeq":             lastSeq,
		"lastSeqFound":        lastOK,
		"lastSeqKind":         lastOp.Kind,
		"rawFrameBytes":       rawMain,
		"diskBytes":           diskMain,
		"compressionRatio":    ratioMain,
		"segmentsAfterWrite":  len(segmentsAfterWrite),
		"segmentsAfterProbe":  len(segmentsAfterProbe),
		"segmentsFinal":       len(segmentsFinal),
		"maxBytes":            c.MaxBytes,
	}

	// ---------- 阶段 5（可选）：GB 级规模压测 ----------
	if c.SoakOps > 0 {
		soakDir := filepath.Join(c.Dir, "soak")
		if err := os.MkdirAll(soakDir, 0o755); err != nil {
			return nil, err
		}
		sl, err := audit.Open(soakDir,
			audit.WithSegmentBytes(16<<20),
			audit.WithMaxBytes(c.MaxBytes),
			audit.WithCompression(true),
		)
		if err != nil {
			return nil, fmt.Errorf("规模压测打开失败: %w", err)
		}
		kind := strings.Repeat("s", c.SoakKindBytes)
		ns := make([]int64, 0, c.SoakOps)
		for i := 0; i < c.SoakOps; i++ {
			t0 := time.Now()
			if _, err := sl.Record(1, kind); err != nil {
				return nil, fmt.Errorf("规模压测第 %d 条失败: %w", i, err)
			}
			ns = append(ns, int64(time.Since(t0)))
		}
		soakWritten := sl.WrittenBytes()
		soakGaps, soakMissing := sl.Check()
		soakContiguous := soakGaps == 0 && soakMissing == 0 && sl.Len() == c.SoakOps
		if err := sl.Close(); err != nil {
			return nil, fmt.Errorf("规模压测关闭失败: %w", err)
		}
		soakDisk := sl.DiskUsage()
		ratio := 0.0
		if soakDisk > 0 {
			ratio = float64(soakWritten) / float64(soakDisk)
		}
		rep.Soak = &soakResult{
			Ops: c.SoakOps, KindBytes: c.SoakKindBytes,
			WrittenBytes: soakWritten, DiskBytes: soakDisk,
			Compression: ratio, Latency: summarize(ns), Contiguous: soakContiguous,
		}
		rep.Main["soakDir"] = soakDir
	}

	// ---------- 六项闸门 ----------
	const oneMS = int64(time.Millisecond)
	latOK := rep.Probe.P99NS <= oneMS && rep.Concurrent.P99NS <= oneMS
	degradeOK := rep.LateProbe.P99NS <= oneMS &&
		(rep.LateProbe.P50NS <= rep.EarlyProbe.P50NS*5 || rep.LateProbe.P50NS <= 200_000)
	diskOK := diskMain <= c.MaxBytes && (rep.Soak == nil || rep.Soak.DiskBytes <= c.MaxBytes)
	consistencyOK := writeErrs == 0 && dupSeq == 0 && contentMismatch == 0 &&
		notFound == 0 && countMismatch == 0 && traceBad == 0 &&
		reopenMismatch == 0 && reopenCountMismatch == 0
	gapOK := gaps1 == 0 && missing1 == 0 && len(missingSeq1) == 0 &&
		gaps2 == 0 && missing2 == 0 && gaps3 == 0 && missing3 == 0 &&
		finalLen == c.Ops+c.ProbeN && lastOK

	rep.Gates = []Gate{
		{
			ID: "gap-zero", Name: "序号断点为 0", Pass: gapOK, Limit: "Gaps=0 且 Missing=0（含三次打开）",
			Evidence: fmt.Sprintf("并发写入后 gaps=%d missing=%d；重开 gaps=%d missing=%d；最终 gaps=%d missing=%d，Len=%d",
				gaps1, missing1, gaps2, missing2, gaps3, missing3, finalLen),
		},
		{
			ID: "trace-zero-missing", Name: "按日志回溯缺失为 0", Pass: consistencyOK && gapOK, Limit: "每条写入 BySeq 命中且内容一致",
			Evidence: fmt.Sprintf("进程内未命中=%d 内容不一致=%d；重开后不一致=%d；inode 回溯异常=%d；重复序号=%d",
				notFound, contentMismatch, reopenMismatch, traceBad, dupSeq),
		},
		{
			ID: "write-latency-1ms", Name: "写入耗时不超过 1ms", Pass: latOK, Limit: "p99 ≤ 1ms",
			Evidence: fmt.Sprintf("增长后顺序探测 %s；并发写入 %s", rep.Probe.line(), rep.Concurrent.line()),
		},
		{
			ID: "disk-2gb", Name: "日志占用不超过 2GB", Pass: diskOK, Limit: fmt.Sprintf("DiskUsage ≤ %d 字节（%.1f GiB）", c.MaxBytes, float64(c.MaxBytes)/(1<<30)),
			Evidence: fmt.Sprintf("主场景物理占用=%s，逻辑帧=%s，压缩比=%.2fx，段数=%d",
				humanBytes(diskMain), humanBytes(rawMain), ratioMain, len(segmentsFinal)),
		},
		{
			ID: "concurrent-consistent", Name: "并发写入计数正确且内容一致", Pass: consistencyOK, Limit: fmt.Sprintf("%d workers × %d 条，计数/内容全对", c.Workers, c.Ops),
			Evidence: fmt.Sprintf("写入错误=%d；inode 计数不符=%d；重开计数不符=%d；并发墙钟=%s",
				writeErrs, countMismatch, reopenCountMismatch, concurrentWall),
		},
		{
			ID: "long-run-no-degradation", Name: "长期运行不退化", Pass: degradeOK && gapOK, Limit: "末批 p99 ≤ 1ms 且 p50 无数量级退化；多轮重开连续",
			Evidence: fmt.Sprintf("首批 %s；末批 %s；历经 %d 个段、三次打开核对连续",
				rep.EarlyProbe.line(), rep.LateProbe.line(), len(segmentsFinal)),
		},
	}
	if rep.Soak != nil {
		rep.Gates = append(rep.Gates, Gate{
			ID: "soak-scale", Name: fmt.Sprintf("GB 级规模压测（%d 条 × %d B Kind）", c.SoakOps, c.SoakKindBytes),
			Pass:  rep.Soak.Contiguous && rep.Soak.DiskBytes <= c.MaxBytes && rep.Soak.Latency.P99NS <= oneMS,
			Limit: "序号连续、占用 ≤ 2GiB、p99 ≤ 1ms",
			Evidence: fmt.Sprintf("逻辑=%s 物理=%s 压缩比=%.1fx；%s；连续=%v",
				humanBytes(rep.Soak.WrittenBytes), humanBytes(rep.Soak.DiskBytes),
				rep.Soak.Compression, rep.Soak.Latency.line(), rep.Soak.Contiguous),
		})
	}
	rep.Pass = true
	for _, g := range rep.Gates {
		if !g.Pass {
			rep.Pass = false
		}
	}
	return rep, nil
}

func printReport(r *report) {
	fmt.Println("==============================================================")
	fmt.Println(" gofs/internal/audit 审计日志验收 (auditcheck)")
	fmt.Println("==============================================================")
	fmt.Printf("时间: %s\n", r.GeneratedAt)
	fmt.Printf("环境: %s %s/%s CPU=%d\n", r.Host["goVersion"], r.Host["goos"], r.Host["goarch"], r.Host["numCPU"])
	fmt.Printf("目录: %s\n", r.Dir)
	fmt.Printf("配置: ops=%d workers=%d inodes=%d kinds=%d segment=%dMiB max=%.1fGiB probe=%d",
		r.Config.Ops, r.Config.Workers, r.Config.Inodes, r.Config.Kinds,
		r.Config.SegmentMB, float64(r.Config.MaxBytes)/(1<<30), r.Config.ProbeN)
	if r.Config.KindBytes > 0 {
		fmt.Printf(" kind-bytes=%d", r.Config.KindBytes)
	}
	if r.Config.SoakOps > 0 {
		fmt.Printf(" soak-ops=%d soak-kind-bytes=%d", r.Config.SoakOps, r.Config.SoakKindBytes)
	}
	fmt.Println()
	m := r.Main
	fmt.Println("\n-- 并发与一致性 --")
	fmt.Printf("总写入=%v 唯一序号=%v 重复序号=%v 写入错误=%v\n", m["ops"], m["uniqueSeq"], m["duplicateSeq"], m["writeErrors"])
	fmt.Printf("首轮 Check: gaps=%v missing=%v (Missing 列表长度=%v)\n", m["gapsPhase1"], m["missingPhase1"], m["missingSeqListLen"])
	fmt.Printf("回溯: 未命中=%v 内容不一致=%v inode 回溯异常=%v 计数不符 inode 数=%v\n",
		m["notFound"], m["contentMismatch"], m["traceBadInodes"], m["countMismatchInodes"])
	fmt.Printf("重开: Len=%v gaps=%v missing=%v 内容不一致=%v 计数不符=%v\n",
		m["reopenLen"], m["reopenGaps"], m["reopenMissing"], m["reopenMismatch"], m["reopenCountMismatch"])
	fmt.Printf("最终: Len=%v gaps=%v missing=%v 末序号=%v 命中=%v kind=%q\n",
		m["finalLen"], m["finalGaps"], m["finalMissing"], m["lastSeq"], m["lastSeqFound"], m["lastSeqKind"])
	fmt.Printf("段数: 写入后=%v 探测后=%v 最终=%v\n", m["segmentsAfterWrite"], m["segmentsAfterProbe"], m["segmentsFinal"])

	fmt.Println("\n-- 耗时 --")
	fmt.Printf("并发写入: %s\n", r.Concurrent.line())
	fmt.Printf("增长后探测(全量): %s\n", r.Probe.line())
	fmt.Printf("前 10%% 批次: %s\n", r.EarlyProbe.line())
	fmt.Printf("后 10%% 批次: %s\n", r.LateProbe.line())

	fmt.Println("\n-- 容量 --")
	fmt.Printf("逻辑帧=%s 物理占用=%s 压缩比=%.2fx 上限=%s\n",
		humanBytes(m["rawFrameBytes"].(int64)), humanBytes(m["diskBytes"].(int64)),
		m["compressionRatio"].(float64), humanBytes(m["maxBytes"].(int64)))
	if r.Soak != nil {
		fmt.Printf("规模压测: 逻辑=%s 物理=%s 压缩比=%.1fx 连续=%v\n",
			humanBytes(r.Soak.WrittenBytes), humanBytes(r.Soak.DiskBytes),
			r.Soak.Compression, r.Soak.Contiguous)
		fmt.Printf("规模压测耗时: %s\n", r.Soak.Latency.line())
	}

	fmt.Println("\n-- 闸门 --")
	for _, g := range r.Gates {
		mark := "PASS"
		if !g.Pass {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %s\n", mark, g.Name)
		fmt.Printf("       要求: %s\n", g.Limit)
		fmt.Printf("       实测: %s\n", g.Evidence)
	}
	fmt.Println("==============================================================")
	if r.Pass {
		fmt.Println("结论: 全部闸门通过（断点 0 / 回溯缺失 0 / p99≤1ms / 占用≤2GB / 并发一致 / 长稳不退化）")
	} else {
		fmt.Println("结论: 存在未通过闸门，见上方 FAIL 项")
	}
	fmt.Println("==============================================================")
}

func writeJSON(path string, r *report) error {
	if dir := filepath.Dir(path); dir != "" {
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

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
