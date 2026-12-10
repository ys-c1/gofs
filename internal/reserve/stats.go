package reserve

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Counters 是预留管理器的累计计数，全部来自原子变量，可并发读取。
type Counters struct {
	NormalWrites     int64 // 普通写入成功次数
	CriticalWrites   int64 // 紧急写入成功次数
	NormalRejected   int64 // 普通写入被拒（空间不足/参数非法）次数
	CriticalRejected int64 // 紧急写入被拒次数
	NormalBytes      int64 // 普通写入累计字节
	CriticalBytes    int64 // 紧急写入累计字节
	Reads            int64 // 读取次数
	ReadErrors       int64 // 读取失败次数（键不存在等）
	Deletes          int64 // 删除成功次数
	DeleteMissing    int64 // 删除不存在键的次数
}

// Stats 收集写入计数与延迟分布。延迟用固定指数桶直方图记录，
// 无切片扩容、无分配，适合写路径上每次调用。
type Stats struct {
	normalWrites     atomic.Int64
	criticalWrites   atomic.Int64
	normalRejected   atomic.Int64
	criticalRejected atomic.Int64
	normalBytes      atomic.Int64
	criticalBytes    atomic.Int64
	reads            atomic.Int64
	readErrors       atomic.Int64
	deletes          atomic.Int64
	deleteMissing    atomic.Int64

	lat latencyHistogram
}

// NewStats 建统计器。
func NewStats() *Stats {
	return &Stats{lat: newLatencyHistogram()}
}

// RecordWrite 记录一次成功写入。
func (s *Stats) RecordWrite(critical bool, n int64, d time.Duration) {
	if critical {
		s.criticalWrites.Add(1)
		s.criticalBytes.Add(n)
	} else {
		s.normalWrites.Add(1)
		s.normalBytes.Add(n)
	}
	s.lat.Observe(d)
}

// RecordReject 记录一次被拒写入（被拒调用的延迟也应计入，
// 因为 SLA 针对的是调用方观测到的 Write 耗时）。
func (s *Stats) RecordReject(critical bool, d time.Duration) {
	if critical {
		s.criticalRejected.Add(1)
	} else {
		s.normalRejected.Add(1)
	}
	s.lat.Observe(d)
}

// RecordRead 记录一次读取。
func (s *Stats) RecordRead(ok bool) {
	s.reads.Add(1)
	if !ok {
		s.readErrors.Add(1)
	}
}

// RecordDelete 记录一次删除。
func (s *Stats) RecordDelete(existed bool) {
	if existed {
		s.deletes.Add(1)
	} else {
		s.deleteMissing.Add(1)
	}
}

// Counters 返回累计计数快照。
func (s *Stats) Counters() Counters {
	return Counters{
		NormalWrites:     s.normalWrites.Load(),
		CriticalWrites:   s.criticalWrites.Load(),
		NormalRejected:   s.normalRejected.Load(),
		CriticalRejected: s.criticalRejected.Load(),
		NormalBytes:      s.normalBytes.Load(),
		CriticalBytes:    s.criticalBytes.Load(),
		Reads:            s.reads.Load(),
		ReadErrors:       s.readErrors.Load(),
		Deletes:          s.deletes.Load(),
		DeleteMissing:    s.deleteMissing.Load(),
	}
}

// LatencyReport 是延迟直方图的分位读数。
type LatencyReport struct {
	Count     int64         // 样本数
	Mean      time.Duration // 平均
	Min       time.Duration
	Max       time.Duration
	P50       time.Duration
	P95       time.Duration
	P99       time.Duration
	P999      time.Duration
	Over8ms   int64 // 耗时严格超过 8ms 的样本数（SLA 红线）
	OverLimit int64 // 超过调用方给定阈值的样本数
}

// Latency 返回当前延迟分位报告。
func (s *Stats) Latency() LatencyReport {
	h := &s.lat
	h.mu.Lock()
	defer h.mu.Unlock()
	rep := LatencyReport{
		Count:   h.count,
		Min:     h.min,
		Max:     h.max,
		Over8ms: h.overCount(8 * time.Millisecond),
	}
	if h.count > 0 {
		rep.Mean = time.Duration(h.sumNs / h.count)
		rep.P50 = h.percentile(0.50)
		rep.P95 = h.percentile(0.95)
		rep.P99 = h.percentile(0.99)
		rep.P999 = h.percentile(0.999)
	}
	return rep
}

// OverLimit 返回耗时超过 limit 的样本数。
func (s *Stats) OverLimit(limit time.Duration) int64 {
	h := &s.lat
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.overCount(limit)
}

// latencyBounds 是直方图上界（纳秒），最后一个桶为溢出桶。
var latencyBounds = []time.Duration{
	100 * time.Nanosecond,
	200 * time.Nanosecond,
	500 * time.Nanosecond,
	time.Microsecond,
	2 * time.Microsecond,
	5 * time.Microsecond,
	10 * time.Microsecond,
	20 * time.Microsecond,
	50 * time.Microsecond,
	100 * time.Microsecond,
	200 * time.Microsecond,
	500 * time.Microsecond,
	time.Millisecond,
	2 * time.Millisecond,
	4 * time.Millisecond,
	8 * time.Millisecond,
	16 * time.Millisecond,
	32 * time.Millisecond,
	64 * time.Millisecond,
}

type latencyHistogram struct {
	mu     sync.Mutex
	counts []int64 // len(latencyBounds)+1，最后一个是 > 最大上界
	count  int64
	sumNs  int64
	min    time.Duration
	max    time.Duration
}

func newLatencyHistogram() latencyHistogram {
	return latencyHistogram{counts: make([]int64, len(latencyBounds)+1), min: -1}
}

// Observe 记录一个样本。
func (h *latencyHistogram) Observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	idx := sort.Search(len(latencyBounds), func(i int) bool { return d <= latencyBounds[i] })
	h.mu.Lock()
	h.counts[idx]++
	h.count++
	h.sumNs += int64(d)
	if h.min < 0 || d < h.min {
		h.min = d
	}
	if d > h.max {
		h.max = d
	}
	h.mu.Unlock()
}

// overCount 返回严格大于 limit 的样本数。
// 桶 i（i < len(bounds)）覆盖 (前一边界, bounds[i]]，
// 因此 d > limit 落在第一个上界严格大于 limit 的桶及其后。
func (h *latencyHistogram) overCount(limit time.Duration) int64 {
	idx := sort.Search(len(latencyBounds), func(i int) bool { return latencyBounds[i] > limit })
	var n int64
	for ; idx < len(h.counts); idx++ {
		n += h.counts[idx]
	}
	return n
}

// percentile 在桶内做线性插值求分位值，调用方持锁。
func (h *latencyHistogram) percentile(q float64) time.Duration {
	if h.count == 0 {
		return 0
	}
	rank := q * float64(h.count)
	var cum int64
	lower := time.Duration(0)
	for i, c := range h.counts {
		upper := time.Duration(1<<63 - 1) // 溢出桶上界按 max 处理
		if i < len(latencyBounds) {
			upper = latencyBounds[i]
		}
		if cum+c >= int64(rank) {
			if c == 0 {
				return lower
			}
			// 目标秩落在本桶内，按桶内位置插值。
			pos := rank - float64(cum)
			frac := pos / float64(c)
			if i == len(h.counts)-1 {
				// 溢出桶没有可靠上界，直接返回观测最大值。
				return h.max
			}
			return lower + time.Duration(float64(upper-lower)*frac)
		}
		cum += c
		lower = upper
	}
	return h.max
}

// Observation 是监控器的一次读数，含时间戳与一致空间报告。
type Observation struct {
	Seq   int64       `json:"seq"`
	At    time.Time   `json:"at"`
	Space SpaceReport `json:"space"`
}

// Monitor 是可用空间监控器：每次 Observe 都从 Manager 的同一把锁内
// 取一致快照，绝不使用会过期的缓存 gauge——事故里“监控 12GB 与实际
// 不符”正是因为监控读的是陈旧/独立记账值。Monitor 另保留最近 ringSize
// 次读数形成环形历史，供统计偏差与抖动分析。
type Monitor struct {
	mgr      *Manager
	mu       sync.Mutex
	seq      int64
	ring     []Observation // 长度固定为 ringSize，按 seq 环形覆盖
	ringSize int
	filled   int
}

// NewMonitor 建监控器，ringSize 为环形历史容量（<=0 取 4096）。
func NewMonitor(mgr *Manager, ringSize int) *Monitor {
	if ringSize <= 0 {
		ringSize = 4096
	}
	return &Monitor{
		mgr:      mgr,
		ring:     make([]Observation, ringSize),
		ringSize: ringSize,
	}
}

// Observe 采集一次当前读数并记入环形历史。
func (mon *Monitor) Observe() Observation {
	obs := Observation{Seq: mon.nextSeq(), At: time.Now(), Space: mon.mgr.Snapshot()}
	mon.mu.Lock()
	idx := (obs.Seq - 1) % int64(mon.ringSize)
	mon.ring[idx] = obs
	if mon.filled < mon.ringSize {
		mon.filled++
	}
	mon.mu.Unlock()
	return obs
}

func (mon *Monitor) nextSeq() int64 {
	mon.mu.Lock()
	mon.seq++
	s := mon.seq
	mon.mu.Unlock()
	return s
}

// Latest 返回最新一次读数；尚未 Observe 过时返回 false。
func (mon *Monitor) Latest() (Observation, bool) {
	mon.mu.Lock()
	defer mon.mu.Unlock()
	if mon.filled == 0 {
		return Observation{}, false
	}
	var latest Observation
	for i := 0; i < mon.filled; i++ {
		o := mon.ring[i]
		if o.Seq > latest.Seq {
			latest = o
		}
	}
	return latest, true
}

// History 返回环形历史副本，按采集序号升序。
func (mon *Monitor) History() []Observation {
	mon.mu.Lock()
	out := make([]Observation, 0, mon.filled)
	for i := 0; i < mon.filled; i++ {
		out = append(out, mon.ring[i])
	}
	mon.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// DeviationPct 计算读数中“监控可用空间”与“按内容字节核算的实际可用”
// 的相对偏差百分比（0~100）。正常实现下两者来自同一临界区，恒为 0。
func (o Observation) DeviationPct() float64 {
	actualFree := o.Space.Total - o.Space.StoredBytes
	observedFree := o.Space.FreeCritical
	if actualFree <= 0 {
		if observedFree == 0 {
			return 0
		}
		return 100
	}
	d := observedFree - actualFree
	if d < 0 {
		d = -d
	}
	return float64(d) / float64(actualFree) * 100
}
