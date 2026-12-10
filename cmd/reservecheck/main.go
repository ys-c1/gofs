// Command reservecheck 重放并验收“预留空间”事故的修复：
//
//	磁盘剩 5% 时普通写入继续、吃光预留 → 300 次紧急写入失败；
//	监控可用空间报 12GB 与实际不符。
//
// 它包含四个阶段：
//  1. incident：GB 级记账重放，naive 错误实现复现事故，修复后的 Pool
//     在 5% 边界挡住全部普通写入、300 笔紧急写入 0 失败、监控偏差为 0；
//  2. concurrent：16 worker × N 笔真实写入-读回，4 个监控采样器并发读数，
//     校验计数、内容一致、观测与实际一致、延迟 p99≤8ms；
//  3. ceiling：并发 1 字节普通申请精确顶到 Total-Reserved（不多占一个预留字节），
//     随后紧急申请精确用尽预留；
//  4. soak：在恰好 1% 空闲的边界上做数万轮写-读-删 churn，校验记账回归、
//     末批延迟不退化、300 笔边界紧急写入全成功。
//
// 输出人类可读门禁表与 JSON 报告（--out）；任一门禁失败则退出码 1。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
	"gofs/internal/reserve"
)

const latencySLA = 8 * time.Millisecond

// Gate 是一条验收门禁。
type Gate struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Pass     bool   `json:"pass"`
	Limit    string `json:"limit"`
	Evidence string `json:"evidence"`
}

// LatencyStats 是精确样本分位统计。
type LatencyStats struct {
	Count    int64 `json:"count"`
	MeanNs   int64 `json:"meanNs"`
	P50Ns    int64 `json:"p50Ns"`
	P95Ns    int64 `json:"p95Ns"`
	P99Ns    int64 `json:"p99Ns"`
	MaxNs    int64 `json:"maxNs"`
	Over8ms  int64 `json:"over8ms"`
	SLAP99Ns int64 `json:"slaP99Ns"`
}

func summarize(ds []time.Duration) LatencyStats {
	cp := append([]time.Duration(nil), ds...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	n := int64(len(cp))
	if n == 0 {
		return LatencyStats{SLAP99Ns: int64(latencySLA)}
	}
	var sum int64
	for _, d := range cp {
		sum += int64(d)
	}
	pick := func(q float64) int64 { return int64(cp[int(q*float64(n-1))]) }
	var over int64
	for _, d := range cp {
		if d > latencySLA {
			over++
		}
	}
	return LatencyStats{
		Count:    n,
		MeanNs:   sum / n,
		P50Ns:    pick(0.50),
		P95Ns:    pick(0.95),
		P99Ns:    pick(0.99),
		MaxNs:    int64(cp[n-1]),
		Over8ms:  over,
		SLAP99Ns: int64(latencySLA),
	}
}

func (l LatencyStats) p99OK() bool { return l.P99Ns <= int64(latencySLA) }

// naivePool 是事故中的错误实现：普通申请不扣预留，监控 gauge 陈旧。
type naivePool struct {
	mu         sync.Mutex
	total      int64
	used       int64
	cachedFree int64
}

func newNaivePool(total, freeAtStart int64) *naivePool {
	return &naivePool{total: total, used: total - freeAtStart, cachedFree: freeAtStart}
}

func (n *naivePool) take(nBytes int64) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if nBytes > n.total-n.used {
		return model.ErrNoSpace
	}
	n.used += nBytes
	return nil
}

func (n *naivePool) actualFree() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.total - n.used
}

func (n *naivePool) monitoredFree() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cachedFree
}

type samplerResult struct {
	samples int64
	bad     int64
	maxDev  float64
}

// startSamplers 启动 k 个按 100µs 节拍读数的监控采样器。
func startSamplers(m *reserve.Manager, k int) (stop chan struct{}, wg *sync.WaitGroup, results []*samplerResult) {
	mon := reserve.NewMonitor(m, 8192)
	stop = make(chan struct{})
	wg = &sync.WaitGroup{}
	for i := 0; i < k; i++ {
		r := &samplerResult{}
		results = append(results, r)
		wg.Add(1)
		go func(r *samplerResult) {
			defer wg.Done()
			ticker := time.NewTicker(100 * time.Microsecond)
			defer ticker.Stop()
			var localMax float64
			for {
				select {
				case <-stop:
					r.maxDev = localMax
					return
				case <-ticker.C:
				}
				o := mon.Observe()
				atomic.AddInt64(&r.samples, 1)
				s := o.Space
				if s.Used != s.StoredBytes || s.FreeCritical != s.Total-s.Used {
					atomic.AddInt64(&r.bad, 1)
				}
				if d := o.DeviationPct(); d > localMax {
					localMax = d
				}
			}
		}(r)
	}
	return stop, wg, results
}

func mergeSamplers(rs []*samplerResult) (samples, bad int64, maxDev float64) {
	for _, r := range rs {
		samples += atomic.LoadInt64(&r.samples)
		bad += atomic.LoadInt64(&r.bad)
		if r.maxDev > maxDev {
			maxDev = r.maxDev
		}
	}
	return
}

type incidentReport struct {
	TotalBytes          int64   `json:"totalBytes"`
	ReserveBytes        int64   `json:"reserveBytes"`
	StartFreeBytes      int64   `json:"startFreeBytes"`
	NaiveEmergencyFails int     `json:"naiveEmergencyFails"`
	NaiveMonitoredFree  int64   `json:"naiveMonitoredFree"`
	NaiveActualFree     int64   `json:"naiveActualFree"`
	NaiveDeviationPct   float64 `json:"naiveDeviationPct"`
	FixedNormalAttempts int     `json:"fixedNormalAttempts"`
	FixedNormalAdmitted int64   `json:"fixedNormalAdmittedBytes"`
	FixedNormalBlocked  int     `json:"fixedNormalBlocked"`
	FixedEmergencyOK    int     `json:"fixedEmergencyOK"`
	FixedEmergencyFails int     `json:"fixedEmergencyFails"`
	FixedFinalFree      int64   `json:"fixedFinalFreeBytes"`
	FixedMonitorMaxDev  float64 `json:"fixedMonitorMaxDevPct"`
}

func runIncident(cfg *config) incidentReport {
	total := int64(cfg.TotalGB) * 1_000_000_000
	reserveBytes := int64(cfg.ReserveGB) * 1_000_000_000
	emg := int64(cfg.EmergencyMiB) << 20
	rep := incidentReport{TotalBytes: total, ReserveBytes: reserveBytes, StartFreeBytes: reserveBytes}

	// --- 错误实现复现事故 ---
	naive := newNaivePool(total, reserveBytes) // 事故起点：剩 5% = 12GB
	chunk := reserveBytes / 100                // 每笔 1% 预留，100 笔恰好吃光
	for i := 0; i < 100; i++ {
		_ = naive.take(chunk) // 错误实现不区分普通/紧急
	}
	rep.NaiveActualFree = naive.actualFree()
	rep.NaiveMonitoredFree = naive.monitoredFree()
	if rep.NaiveActualFree > 0 {
		rep.NaiveDeviationPct = float64(rep.NaiveMonitoredFree-rep.NaiveActualFree) / float64(total) * 100
	} else {
		rep.NaiveDeviationPct = 100
	}
	for i := 0; i < cfg.Emergency; i++ {
		if err := naive.take(emg); err != nil {
			rep.NaiveEmergencyFails++
		}
	}

	// --- 修复后的 Pool 重放同一起点 ---
	p, err := reserve.New(total, reserveBytes)
	if err != nil {
		panic(err)
	}
	// 既有普通负载已把非预留区填满：普通申请恰好可记账 total-reserve。
	if err := p.Take(total-reserveBytes, false); err != nil {
		panic(err)
	}
	ledgerUsed := total - reserveBytes // 检查者自己的独立账本
	maxDev := 0.0
	check := func() {
		s := p.Snapshot()
		if d := abs64(s.Used - ledgerUsed); d > 0 {
			if dev := float64(d) / float64(total) * 100; dev > maxDev {
				maxDev = dev
			}
		}
	}
	check()
	// 普通写入洪峰：16 笔 128MiB（合计 2GB 尝试量），边界上必须全拒。
	const barrage = 16
	barrageBytes := int64(128) << 20
	for i := 0; i < barrage; i++ {
		rep.FixedNormalAttempts++
		if err := p.Take(barrageBytes, false); err == nil {
			rep.FixedNormalAdmitted += barrageBytes
			ledgerUsed += barrageBytes
		} else if err == model.ErrNoSpace {
			rep.FixedNormalBlocked++
		}
		check()
	}
	// 300 笔紧急写入（每笔 4MiB，共 1.2GiB < 12GB 预留）。
	for i := 0; i < cfg.Emergency; i++ {
		if err := p.Take(emg, true); err != nil {
			rep.FixedEmergencyFails++
		} else {
			rep.FixedEmergencyOK++
			ledgerUsed += emg
		}
		check()
	}
	rep.FixedFinalFree = p.FreeCritical()
	rep.FixedMonitorMaxDev = maxDev
	return rep
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

type concurrentReport struct {
	Ops               int          `json:"ops"`
	Workers           int          `json:"workers"`
	WriteErrors       int64        `json:"writeErrors"`
	ImmediateMismatch int64        `json:"immediateMismatch"`
	FinalMismatch     int64        `json:"finalMismatch"`
	SamplerSamples    int64        `json:"samplerSamples"`
	ObservationBad    int64        `json:"observationBad"`
	MaxDeviationPct   float64      `json:"maxDeviationPct"`
	Latency           LatencyStats `json:"latency"`
	HistogramOver8ms  int64        `json:"histogramOver8ms"`
	VerifyOK          bool         `json:"verifyOk"`
}

// payloadAt 确定性生成第 w 个 worker 第 i 笔写入的内容。
func payloadAt(w, i int) []byte {
	size := 16 + (i*7+w*3)%240
	p := make([]byte, size)
	for j := range p {
		p[j] = byte((w*31 + i*17 + j*7) & 0xff)
	}
	return p
}

func runConcurrent(cfg *config) concurrentReport {
	workers := cfg.Workers
	per := cfg.Ops / workers
	totalOps := workers * per
	m, err := reserve.NewManager(512<<20, 64<<20) // 512MiB / 64MiB 预留
	if err != nil {
		panic(err)
	}
	stop, swg, srs := startSamplers(m, 4)

	var wg sync.WaitGroup
	var writeErrors, immMismatch atomic.Int64
	var latMu sync.Mutex
	var samples []time.Duration
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, per)
			for i := 0; i < per; i++ {
				key := fmt.Sprintf("c-w%d-i%d", w, i)
				payload := payloadAt(w, i)
				critical := i%7 == 0
				start := time.Now()
				err := m.Write(key, payload, critical)
				d := time.Since(start)
				local = append(local, d)
				if err != nil {
					writeErrors.Add(1)
					continue
				}
				got, rerr := m.Read(key)
				if rerr != nil || !bytesEqual(got, payload) {
					immMismatch.Add(1)
				}
			}
			latMu.Lock()
			samples = append(samples, local...)
			latMu.Unlock()
		}(w)
	}
	wg.Wait()
	close(stop)
	swg.Wait()

	// 全量独立复算。
	var finalMismatch int64
	for w := 0; w < workers; w++ {
		for i := 0; i < per; i++ {
			key := fmt.Sprintf("c-w%d-i%d", w, i)
			got, err := m.Read(key)
			if err != nil || !bytesEqual(got, payloadAt(w, i)) {
				finalMismatch++
			}
		}
	}
	verifyOK := m.Verify() == nil
	samp, bad, maxDev := mergeSamplers(srs)
	lat := summarize(samples)
	histOver8 := m.Stats().Latency().Over8ms
	return concurrentReport{
		Ops: totalOps, Workers: workers,
		WriteErrors:       writeErrors.Load(),
		ImmediateMismatch: immMismatch.Load(),
		FinalMismatch:     finalMismatch,
		SamplerSamples:    samp,
		ObservationBad:    bad,
		MaxDeviationPct:   maxDev,
		Latency:           lat,
		HistogramOver8ms:  histOver8,
		VerifyOK:          verifyOK,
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

type ceilingReport struct {
	Total        int64 `json:"total"`
	Reserve      int64 `json:"reserve"`
	Workers      int   `json:"workers"`
	NormalOK     int64 `json:"normalOk"`
	NormalExpect int64 `json:"normalExpect"`
	CriticalOK   int64 `json:"criticalOk"`
	CriticalFail int64 `json:"criticalFail"`
	VerifyOK     bool  `json:"verifyOk"`
}

// runCeiling 并发 1 字节普通申请必须精确顶到 Total-Reserve。
func runCeiling(workers int) ceilingReport {
	const total, reserveCap = int64(200_000), int64(20_000) // 10% 预留，普通容量 180000
	m, err := reserve.NewManager(total, reserveCap)
	if err != nil {
		panic(err)
	}
	var normalOK atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			i := 0
			for {
				key := fmt.Sprintf("ceil-n-%d-%d", w, i)
				if err := m.Write(key, []byte("N"), false); err != nil {
					return // 到顶即止
				}
				normalOK.Add(1)
				i++
			}
		}(w)
	}
	wg.Wait()
	var criticalOK, criticalFail int64
	for i := 0; i < int(reserveCap); i++ {
		key := fmt.Sprintf("ceil-c-%06d", i)
		if err := m.Write(key, []byte("C"), true); err != nil {
			criticalFail++
		} else {
			criticalOK++
		}
	}
	return ceilingReport{
		Total: total, Reserve: reserveCap, Workers: workers,
		NormalOK: normalOK.Load(), NormalExpect: total - reserveCap,
		CriticalOK: criticalOK, CriticalFail: criticalFail,
		VerifyOK: m.Verify() == nil,
	}
}

type soakReport struct {
	Total              int64        `json:"total"`
	Reserve            int64        `json:"reserve"`
	Cycles             int          `json:"cycles"`
	Workers            int          `json:"workers"`
	NormalProbes       int64        `json:"normalProbesRejected"`
	AccountingRestored bool         `json:"accountingRestored"`
	LenRestored        bool         `json:"lenRestored"`
	VerifyOK           bool         `json:"verifyOk"`
	SamplerBad         int64        `json:"samplerBad"`
	MaxDeviationPct    float64      `json:"maxDeviationPct"`
	Overall            LatencyStats `json:"overallLatency"`
	FirstP50Ns         int64        `json:"firstBatchP50Ns"`
	LastP50Ns          int64        `json:"lastBatchP50Ns"`
	LastP99Ns          int64        `json:"lastBatchP99Ns"`
	BoundaryEmgOK      int          `json:"boundaryEmergencyOk"`
	BoundaryEmgFail    int          `json:"boundaryEmergencyFail"`
	FinalFree          int64        `json:"finalFreeBytes"`
}

func runSoak(cfg *config) soakReport {
	const total, reserveCap = int64(1_000_000), int64(10_000) // 恰好 1%
	m, err := reserve.NewManager(total, reserveCap)
	if err != nil {
		panic(err)
	}
	const baseKeys, baseSize = 990, 1000
	basePayload := make([]byte, baseSize)
	for i := range basePayload {
		basePayload[i] = 'b'
	}
	for i := 0; i < baseKeys; i++ {
		if err := m.Write(fmt.Sprintf("soak-base-%03d", i), basePayload, false); err != nil {
			panic(err)
		}
	}

	stop, swg, srs := startSamplers(m, 2)
	workers := cfg.Workers
	per := cfg.SoakCycles / workers
	cycles := workers * per

	var wg sync.WaitGroup
	var rejected atomic.Int64
	var latMu sync.Mutex
	var samples []time.Duration
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, per)
			for c := 0; c < per; c++ {
				key := fmt.Sprintf("soak-%d-%d", w, c)
				payload := []byte(fmt.Sprintf("rec-%d-%05d", w, c))
				start := time.Now()
				if err := m.Write(key, payload, true); err != nil {
					panic(fmt.Sprintf("soak 紧急写入失败 %s: %v", key, err))
				}
				local = append(local, time.Since(start))
				got, err := m.Read(key)
				if err != nil || !bytesEqual(got, payload) {
					panic(fmt.Sprintf("soak 读回不一致 %s", key))
				}
				if !m.Delete(key) {
					panic(fmt.Sprintf("soak 删除失败 %s", key))
				}
				if err := m.Write(fmt.Sprintf("soak-n-%d-%d", w, c), make([]byte, 32), false); err == model.ErrNoSpace {
					rejected.Add(1)
				} else if err != nil {
					panic(fmt.Sprintf("soak 普通试探意外错误: %v", err))
				}
			}
			latMu.Lock()
			samples = append(samples, local...)
			latMu.Unlock()
		}(w)
	}
	wg.Wait()
	close(stop)
	swg.Wait()

	rep := soakReport{
		Total: total, Reserve: reserveCap, Cycles: cycles, Workers: workers,
		NormalProbes: rejected.Load(), VerifyOK: m.Verify() == nil,
	}
	snap := m.Snapshot()
	rep.AccountingRestored = snap.Used == total-reserveCap && snap.StoredBytes == total-reserveCap && snap.FreeCritical == reserveCap
	rep.LenRestored = m.Len() == baseKeys
	_, rep.SamplerBad, rep.MaxDeviationPct = mergeSamplers(srs)
	rep.Overall = summarize(samples)
	q := len(samples) / 10
	rep.FirstP50Ns = summarize(samples[:q]).P50Ns
	last := samples[len(samples)-q:]
	lastSum := summarize(last)
	rep.LastP50Ns = lastSum.P50Ns
	rep.LastP99Ns = lastSum.P99Ns

	// 边界上 300 笔 32B 紧急写入（9600 <= 10000 预留）。
	for i := 0; i < 300; i++ {
		key := fmt.Sprintf("soak-emg-%03d", i)
		payload := make([]byte, 32)
		for j := range payload {
			payload[j] = byte(i)
		}
		if err := m.Write(key, payload, true); err != nil {
			rep.BoundaryEmgFail++
			continue
		}
		rep.BoundaryEmgOK++
		got, _ := m.Read(key)
		if !bytesEqual(got, payload) {
			rep.BoundaryEmgFail++
		}
	}
	rep.FinalFree = m.Snapshot().FreeCritical
	for i := 0; i < 300; i++ {
		m.Delete(fmt.Sprintf("soak-emg-%03d", i))
	}
	return rep
}

type config struct {
	TotalGB      int
	ReserveGB    int
	Emergency    int
	EmergencyMiB int
	Workers      int
	Ops          int
	SoakCycles   int
	Out          string
}

func main() {
	cfg := &config{}
	flag.IntVar(&cfg.TotalGB, "total-gb", 240, "磁盘总量（十进制 GB）")
	flag.IntVar(&cfg.ReserveGB, "reserve-gb", 12, "紧急预留量（十进制 GB，默认=5%）")
	flag.IntVar(&cfg.Emergency, "emergency", 300, "事故中的紧急任务写入次数")
	flag.IntVar(&cfg.EmergencyMiB, "emergency-mib", 4, "每笔紧急写入大小（MiB）")
	flag.IntVar(&cfg.Workers, "workers", 16, "并发 worker 数")
	flag.IntVar(&cfg.Ops, "ops", 100000, "并发阶段总写入数（按 workers 整除）")
	flag.IntVar(&cfg.SoakCycles, "soak-cycles", 50000, "1% 边界 soak 循环数（按 workers 整除）")
	flag.StringVar(&cfg.Out, "out", "artifacts/reserve-acceptance.json", "JSON 报告输出路径（- 表示只输出到 stdout）")
	flag.Parse()

	started := time.Now()
	inc := runIncident(cfg)
	conc := runConcurrent(cfg)
	ceil := runCeiling(cfg.Workers)
	soak := runSoak(cfg)

	gates := buildGates(inc, conc, ceil, soak)
	pass := true
	for _, g := range gates {
		if !g.Pass {
			pass = false
		}
	}

	report := map[string]any{
		"tool":        "gofs/internal/reserve cmd/reservecheck",
		"generatedAt": time.Now().Format(time.RFC3339),
		"wallMs":      time.Since(started).Milliseconds(),
		"host": map[string]any{
			"goVersion": runtime.Version(),
			"goos":      runtime.GOOS,
			"goarch":    runtime.GOARCH,
			"numCPU":    runtime.NumCPU(),
		},
		"config":     cfg,
		"incident":   inc,
		"concurrent": conc,
		"ceiling":    ceil,
		"soak":       soak,
		"gates":      gates,
		"pass":       pass,
	}

	printSummary(gates, inc, conc, ceil, soak)

	if cfg.Out != "" && cfg.Out != "-" {
		if err := os.MkdirAll(filepath.Dir(cfg.Out), 0o755); err == nil {
			if b, err := json.MarshalIndent(report, "", "  "); err == nil {
				if err := os.WriteFile(cfg.Out, b, 0o644); err != nil {
					fmt.Fprintf(os.Stderr, "写报告失败：%v\n", err)
				} else {
					fmt.Printf("\nJSON 报告：%s\n", cfg.Out)
				}
			}
		}
	} else {
		b, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(b))
	}
	if !pass {
		os.Exit(1)
	}
}

func buildGates(inc incidentReport, conc concurrentReport, ceil ceilingReport, soak soakReport) []Gate {
	var gs []Gate
	add := func(id, name, limit string, ok bool, evidence string) {
		gs = append(gs, Gate{ID: id, Name: name, Pass: ok, Limit: limit, Evidence: evidence})
	}

	add("incident-naive-reproduced", "错误实现复现事故（对照）",
		"naive 紧急失败=300 且监控陈旧偏差≈100%",
		inc.NaiveEmergencyFails == 300 && inc.NaiveActualFree == 0 && inc.NaiveMonitoredFree == inc.ReserveBytes,
		fmt.Sprintf("naive 吃光 %dGB 预留后实际空闲=0、监控仍报 %dGB；紧急失败 %d/300；偏差 %.1f%%",
			inc.ReserveBytes/1_000_000_000, inc.NaiveMonitoredFree/1_000_000_000, inc.NaiveEmergencyFails, inc.NaiveDeviationPct))

	add("normal-never-touches-reserve", "普通写入不得动用预留",
		"5% 边界普通准入字节=0；并发顶顶精确等于 Total-Reserve",
		inc.FixedNormalAdmitted == 0 && inc.FixedNormalBlocked == inc.FixedNormalAttempts &&
			ceil.NormalOK == ceil.NormalExpect && ceil.CriticalFail == 0,
		fmt.Sprintf("GB 重放：普通尝试 %d 笔全拒、准入 %d 字节；并发 ceiling：普通成功 %d/%d，随后紧急成功 %d/%d",
			inc.FixedNormalAttempts, inc.FixedNormalAdmitted, ceil.NormalOK, ceil.NormalExpect, ceil.CriticalOK, ceil.Reserve))

	add("emergency-zero-failures", "紧急写入失败为 0",
		"GB 事故重放 300/300；1% 边界 300/300；ceiling 预留内全成功",
		inc.FixedEmergencyFails == 0 && inc.FixedEmergencyOK == 300 &&
			soak.BoundaryEmgFail == 0 && soak.BoundaryEmgOK == 300 && ceil.CriticalFail == 0,
		fmt.Sprintf("事故重放紧急成功 %d/300（失败 %d）；1%% 边界紧急 %d/300；ceiling 紧急 %d 笔失败 %d",
			inc.FixedEmergencyOK, inc.FixedEmergencyFails, soak.BoundaryEmgOK, ceil.CriticalOK, ceil.CriticalFail))

	add("stats-deviation-le-1pct", "统计偏差不超过 1%",
		"所有监控采样点相对偏差 ≤ 1%",
		inc.FixedMonitorMaxDev <= 1.0 && conc.MaxDeviationPct <= 1.0 && soak.MaxDeviationPct <= 1.0,
		fmt.Sprintf("GB 账本偏差 %.4f%%；并发阶段最大 %.4f%%（%d 采样）；soak 最大 %.4f%%（采样矛盾 %d）",
			inc.FixedMonitorMaxDev, conc.MaxDeviationPct, conc.SamplerSamples, soak.MaxDeviationPct, soak.SamplerBad))

	add("read-after-write-consistent", "写入后读到的一致",
		"即时读回与全量复算 mismatch=0",
		conc.ImmediateMismatch == 0 && conc.FinalMismatch == 0 && conc.VerifyOK && soak.VerifyOK,
		fmt.Sprintf("并发 %d 笔：即时不一致 %d、全量不一致 %d；Manager.Verify 并发=%v soak=%v",
			conc.Ops, conc.ImmediateMismatch, conc.FinalMismatch, conc.VerifyOK, soak.VerifyOK))

	add("concurrent-observation-exact", "并发写入时观测可用空间与实际一致",
		"采样报告 Used==StoredBytes 且空闲恒等式成立，矛盾=0",
		conc.ObservationBad == 0 && soak.SamplerBad == 0 && conc.SamplerSamples > 0,
		fmt.Sprintf("并发阶段 %d 次采样矛盾 %d；soak 阶段采样矛盾 %d", conc.SamplerSamples, conc.ObservationBad, soak.SamplerBad))

	add("write-latency-p99-8ms", "写入延迟不超过 8ms（p99）",
		"端到端 Write p99 ≤ 8ms 且无样本超过 8ms",
		conc.Latency.p99OK() && conc.Latency.Over8ms == 0 && soak.Overall.p99OK() && soak.Overall.Over8ms == 0,
		fmt.Sprintf("并发 n=%d p50=%s p99=%s max=%s 超8ms=%d（直方图 %d）；soak n=%d p99=%s max=%s 超8ms=%d",
			conc.Latency.Count, ns(conc.Latency.P50Ns), ns(conc.Latency.P99Ns), ns(conc.Latency.MaxNs),
			conc.Latency.Over8ms, conc.HistogramOver8ms,
			soak.Overall.Count, ns(soak.Overall.P99Ns), ns(soak.Overall.MaxNs), soak.Overall.Over8ms))

	add("boundary-1pct-soak-no-degradation", "只剩 1% 边界长期运行不退化",
		"50k 轮 churn 后记账/键数精确回归；末批 p99≤8ms 且 p50 无百倍退化",
		soak.AccountingRestored && soak.LenRestored && soak.NormalProbes == int64(soak.Cycles) &&
			soak.LastP99Ns <= int64(latencySLA) &&
			(soak.FirstP50Ns == 0 || soak.LastP50Ns <= soak.FirstP50Ns*100),
		fmt.Sprintf("cycles=%d 普通拒绝=%d；记账回归=%v 键数回归=%v；首批 p50=%s 末批 p50=%s 末批 p99=%s；收尾 Free=%d",
			soak.Cycles, soak.NormalProbes, soak.AccountingRestored, soak.LenRestored,
			ns(soak.FirstP50Ns), ns(soak.LastP50Ns), ns(soak.LastP99Ns), soak.FinalFree))

	return gs
}

func ns(v int64) string {
	if v <= 0 {
		return "0"
	}
	d := time.Duration(v)
	switch {
	case d < time.Microsecond:
		return fmt.Sprintf("%dns", v)
	case d < time.Millisecond:
		return fmt.Sprintf("%.2fµs", float64(d)/float64(time.Microsecond))
	default:
		return fmt.Sprintf("%.3fms", float64(d)/float64(time.Millisecond))
	}
}

func printSummary(gates []Gate, inc incidentReport, conc concurrentReport, ceil ceilingReport, soak soakReport) {
	fmt.Println("================ reserve 验收门禁 ================")
	for _, g := range gates {
		mark := "PASS"
		if !g.Pass {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %-38s %s\n", mark, g.ID, g.Name)
		fmt.Printf("       限值：%s\n", g.Limit)
		fmt.Printf("       证据：%s\n", g.Evidence)
	}
	fmt.Println("------------------------------------------------")
	fmt.Printf("事故对照：naive 紧急失败 %d/300（监控 %dGB vs 实际 %dGB）；修复后紧急成功 %d/300、普通准入 %d 字节\n",
		inc.NaiveEmergencyFails, inc.NaiveMonitoredFree/1_000_000_000, inc.NaiveActualFree/1_000_000_000,
		inc.FixedEmergencyOK, inc.FixedNormalAdmitted)
	fmt.Printf("并发：ops=%d errors=%d mismatch=%d 采样矛盾=%d 偏差max=%.4f%% latency p99=%s max=%s over8ms=%d\n",
		conc.Ops, conc.WriteErrors, conc.ImmediateMismatch+conc.FinalMismatch, conc.ObservationBad,
		conc.MaxDeviationPct, ns(conc.Latency.P99Ns), ns(conc.Latency.MaxNs), conc.Latency.Over8ms)
	fmt.Printf("ceiling：普通成功 %d/%d；紧急成功 %d 失败 %d\n",
		ceil.NormalOK, ceil.NormalExpect, ceil.CriticalOK, ceil.CriticalFail)
	fmt.Printf("1%% soak：cycles=%d 记账回归=%v 末批 p99=%s 紧急 %d/300\n",
		soak.Cycles, soak.AccountingRestored, ns(soak.LastP99Ns), soak.BoundaryEmgOK)
	pass := true
	for _, g := range gates {
		if !g.Pass {
			pass = false
		}
	}
	if pass {
		fmt.Println("结论：全部门禁通过 ✅")
	} else {
		fmt.Println("结论：存在未通过门禁 ❌")
	}
}
