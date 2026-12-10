package defrag

import (
	"container/heap"
	"math"
	"math/rand"
	"sort"
	"time"
)

// LatencyPolicy 选择延迟仿真的整理调度策略。
type LatencyPolicy int

const (
	// LatencyIdle 无整理：纯前台读流，用于校准题面健康基线 p99≈4ms。
	LatencyIdle LatencyPolicy = iota
	// LatencyNaive 故障对照：1200 个整段大 I/O 批次同步背靠背、FIFO 争用。
	LatencyNaive
	// LatencySmart 修复策略：1MiB 小量子、读优先在量子边界调度、量子间退让。
	LatencySmart
	// LatencyBaseline 同计划的最大吞吐基线：量子背靠背、FIFO、有读流。
	LatencyBaseline
	// LatencyMigOnly 最大吞吐基线且无读流（纯搬迁原始耗时，做耗时比分母）。
	LatencyMigOnly
)

// LatencyConfig 是排队模型参数。时间一律用纳秒；字节用于换算量子服务时间。
type LatencyConfig struct {
	Seed                 int64
	Reads                int
	ReadRatePerSec       float64
	Policy               LatencyPolicy
	ReadPriority         bool
	QuantumBytes         int64
	BandwidthBytesPerSec float64
	QuantumOverheadNS    int64
	YieldGapNS           int64
	LiveBytes            int64
	NaiveMoves           int
	NaiveBatchMinNS      int64
	NaiveBatchMaxNS      int64
}

// LatencyResult 是仿真测得的读延迟分布与搬迁时间线指标。
type LatencyResult struct {
	Samples             int   `json:"samples"`
	P50NS               int64 `json:"p50Ns"`
	P95NS               int64 `json:"p95Ns"`
	P99NS               int64 `json:"p99Ns"`
	P999NS              int64 `json:"p999Ns"`
	MaxNS               int64 `json:"maxNs"`
	MigrationMakespanNS int64 `json:"migrationMakespanNs"`
	MaxQueue            int   `json:"maxQueue"`
	QuantumCount        int   `json:"quantumCount"`
}

type simJob struct {
	arrive int64
	svc    int64
	kind   int // 0=read 1=mig
}

type simEvent struct {
	t    int64
	seq  int
	kind int // 0=read-arrival 1=mig-arrival 2=completion 3=mig-driver
	pay  int64
}

type eventHeap []simEvent

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if h[i].t != h[j].t {
		return h[i].t < h[j].t
	}
	return h[i].seq < h[j].seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(simEvent)) }
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// SimulateLatency 跑一个确定性单设备排队仿真。
//
// 模型口径（在验收报告中明确声明）：块设备是单服务器 FIFO；前台读为
// Poisson 到达，服务时间用校准混合分布（92% 快读 0.15–1.25ms、8% 慢读
// 1.5–4.5ms），使无整理时 p99≈4ms，对齐题面基线；整理 I/O 的服务时间
// 由量子字节数/带宽+固定开销得到。Smart 策略在选下一个作业时优先读，
// 且每个量子非抢占、量子之间按 YieldGap 退让——对应真实引擎的量子切片
// 与 Throttle 策略。Naive 策略用 55–135ms 的整段批次复现题面 150ms 级
// 尾延迟。该模型测的是“调度策略对尾延迟的影响”，一致性则由真实
// goroutine + 真实字节拷贝 + -race 测试保证。
func SimulateLatency(cfg LatencyConfig) LatencyResult {
	rng := rand.New(rand.NewSource(cfg.Seed))
	if cfg.Reads < 0 {
		cfg.Reads = 0
	}
	if cfg.ReadRatePerSec <= 0 {
		cfg.ReadRatePerSec = 200
	}
	if cfg.QuantumBytes <= 0 {
		cfg.QuantumBytes = 1 << 20
	}
	if cfg.BandwidthBytesPerSec <= 0 {
		cfg.BandwidthBytesPerSec = 400 << 20
	}
	if cfg.QuantumOverheadNS <= 0 {
		cfg.QuantumOverheadNS = 200_000
	}
	if cfg.NaiveMoves <= 0 {
		cfg.NaiveMoves = 1200
	}
	if cfg.NaiveBatchMinNS <= 0 {
		cfg.NaiveBatchMinNS = 55 * int64(time.Millisecond)
	}
	if cfg.NaiveBatchMaxNS <= cfg.NaiveBatchMinNS {
		cfg.NaiveBatchMaxNS = 135 * int64(time.Millisecond)
	}

	qh := &eventHeap{}
	heap.Init(qh)
	seq := 0
	push := func(t int64, kind int, pay int64) {
		heap.Push(qh, simEvent{t: t, seq: seq, kind: kind, pay: pay})
		seq++
	}

	readSvc := func() int64 {
		if rng.Float64() < 0.92 {
			return 150_000 + int64(rng.Float64()*1_100_000)
		}
		return 1_500_000 + int64(rng.Float64()*3_000_000)
	}
	quantumSvc := func() int64 {
		base := float64(cfg.QuantumBytes) * 1e9 / cfg.BandwidthBytesPerSec
		jitter := 0.92 + 0.16*rng.Float64()
		return int64(base*jitter) + cfg.QuantumOverheadNS
	}

	// Poisson 读到达（时间单位 ns）。
	ratePerNS := cfg.ReadRatePerSec / 1e9
	t := int64(0)
	for i := 0; i < cfg.Reads; i++ {
		u := rng.Float64()
		if u >= 1 {
			u = 1 - 1e-12
		}
		gap := int64(-math.Log(1-u) / ratePerNS)
		if gap <= 0 {
			gap = 1
		}
		t += gap
		push(t, 0, 0)
	}

	nq := 0
	if cfg.LiveBytes > 0 && cfg.QuantumBytes > 0 {
		nq = int((cfg.LiveBytes + cfg.QuantumBytes - 1) / cfg.QuantumBytes)
	}

	switch cfg.Policy {
	case LatencySmart:
		push(0, 3, 0) // 驱动启动
	case LatencyNaive:
		push(0, 3, 0)
	case LatencyBaseline, LatencyMigOnly:
		tt := int64(0)
		for i := 0; i < nq; i++ {
			svc := quantumSvc()
			push(tt, 1, svc)
			tt += int64(float64(cfg.QuantumBytes) * 1e9 / cfg.BandwidthBytesPerSec)
		}
	}

	var q []simJob
	busy := false
	var cur simJob
	var latencies []int64
	migDone := 0
	migMakespan := int64(0)
	maxQ := 0

	selectJob := func() (simJob, bool) {
		if len(q) == 0 {
			return simJob{}, false
		}
		if cfg.ReadPriority {
			for i, j := range q {
				if j.kind == 0 {
					q = append(q[:i], q[i+1:]...)
					return j, true
				}
			}
		}
		j := q[0]
		q = q[1:]
		return j, true
	}
	start := func(now int64) {
		if busy {
			return
		}
		j, ok := selectJob()
		if !ok {
			return
		}
		busy = true
		cur = j
		push(now+j.svc, 2, 0)
	}

	guard := 0
	for qh.Len() > 0 && guard < 5_000_000 {
		guard++
		ev := heap.Pop(qh).(simEvent)
		now := ev.t
		switch ev.kind {
		case 0: // 读到达
			q = append(q, simJob{arrive: now, svc: readSvc(), kind: 0})
		case 1: // 预排的搬迁量子到达
			q = append(q, simJob{arrive: now, svc: ev.pay, kind: 1})
		case 3: // 动态搬迁驱动：发出下一个作业
			if cfg.Policy == LatencySmart && migDone < nq {
				q = append(q, simJob{arrive: now, svc: quantumSvc(), kind: 1})
			} else if cfg.Policy == LatencyNaive && migDone < cfg.NaiveMoves {
				span := cfg.NaiveBatchMaxNS - cfg.NaiveBatchMinNS
				svc := cfg.NaiveBatchMinNS + int64(rng.Float64()*float64(span))
				q = append(q, simJob{arrive: now, svc: svc, kind: 1})
			}
		case 2: // 作业完成
			if cur.kind == 0 {
				latencies = append(latencies, now-cur.arrive)
			} else {
				migDone++
				migMakespan = now
				if cfg.Policy == LatencySmart && migDone < nq {
					push(now+cfg.YieldGapNS, 3, 0)
				} else if cfg.Policy == LatencyNaive && migDone < cfg.NaiveMoves {
					push(now, 3, 0)
				}
			}
			busy = false
		}
		if len(q) > maxQ {
			maxQ = len(q)
		}
		start(now)
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	res := LatencyResult{
		Samples:             len(latencies),
		MigrationMakespanNS: migMakespan,
		MaxQueue:            maxQ,
		QuantumCount:        nq,
	}
	if len(latencies) > 0 {
		pick := func(p float64) int64 {
			idx := int(p * float64(len(latencies)-1))
			return latencies[idx]
		}
		res.P50NS = pick(0.50)
		res.P95NS = pick(0.95)
		res.P99NS = pick(0.99)
		res.P999NS = pick(0.999)
		res.MaxNS = latencies[len(latencies)-1]
	}
	return res
}

// StoryLatencyConfig 返回与题面规模校准的三组延迟模型配置。
func StoryLatencyConfig(scopeLiveBytes int64) (idle, naive, smart, baseline LatencyConfig) {
	idle = LatencyConfig{Seed: 23, Reads: 20000, ReadRatePerSec: 200, Policy: LatencyIdle}
	naive = LatencyConfig{
		Seed: 23, Reads: 20000, ReadRatePerSec: 200, Policy: LatencyNaive,
		NaiveMoves:      1200,
		NaiveBatchMinNS: 55 * int64(time.Millisecond),
		NaiveBatchMaxNS: 135 * int64(time.Millisecond),
	}
	smart = LatencyConfig{
		Seed: 23, Reads: 20000, ReadRatePerSec: 200, Policy: LatencySmart,
		ReadPriority: true, QuantumBytes: 1 << 20, BandwidthBytesPerSec: 400 << 20,
		QuantumOverheadNS: 200_000, YieldGapNS: 200_000, LiveBytes: scopeLiveBytes,
	}
	baseline = LatencyConfig{
		Seed: 23, Reads: 0, Policy: LatencyMigOnly,
		QuantumBytes: 1 << 20, BandwidthBytesPerSec: 400 << 20,
		QuantumOverheadNS: 200_000, LiveBytes: scopeLiveBytes,
	}
	return idle, naive, smart, baseline
}

// DurationRatio 返回在线整理耗时相对最大吞吐基线的倍数（<=1.5 为达标）。
func DurationRatio(online, baseline LatencyResult) float64 {
	if baseline.MigrationMakespanNS <= 0 {
		return 0
	}
	return float64(online.MigrationMakespanNS) / float64(baseline.MigrationMakespanNS)
}
