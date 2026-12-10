package dual

import (
	"sort"
	"sync"
)

// Histogram 是线程安全的延迟采样器（内部存纳秒），用于计算 p50/p99/max。
// 性能验收只需要分位数与均值，任务规模下保留全部样本内存可控。
type Histogram struct {
	mu      sync.Mutex
	samples []int64
}

// NewHistogram 创建采样器。
func NewHistogram() *Histogram { return &Histogram{} }

// Record 记录一次延迟（纳秒）。
func (h *Histogram) Record(d int64) {
	h.mu.Lock()
	h.samples = append(h.samples, d)
	h.mu.Unlock()
}

// Snapshot 返回排序后的样本副本（纳秒）。
func (h *Histogram) Snapshot() []int64 {
	h.mu.Lock()
	out := append([]int64(nil), h.samples...)
	h.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// PercentileNs 返回 p 分位（0..100，最近秩）纳秒，无样本返回 0。
func (h *Histogram) PercentileNs(p float64) int64 {
	s := h.Snapshot()
	if len(s) == 0 {
		return 0
	}
	if p <= 0 {
		return s[0]
	}
	if p >= 100 {
		return s[len(s)-1]
	}
	idx := int(float64(len(s)-1) * (p / 100))
	return s[idx]
}

// Count 返回样本数。
func (h *Histogram) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.samples)
}

// LatencyStats 是一组延迟统计（微秒，便于报告与阈值比较）。
type LatencyStats struct {
	Count  int     `json:"count"`
	P50Us  int64   `json:"p50Us"`
	P95Us  int64   `json:"p95Us"`
	P99Us  int64   `json:"p99Us"`
	MaxUs  int64   `json:"maxUs"`
	MeanUs float64 `json:"meanUs"`
}

// StatsUs 计算微秒单位的分位统计。
func (h *Histogram) StatsUs() LatencyStats {
	s := h.Snapshot()
	if len(s) == 0 {
		return LatencyStats{}
	}
	var sum int64
	for _, v := range s {
		sum += v
	}
	atNs := func(p float64) int64 {
		idx := int(float64(len(s)-1) * (p / 100))
		return s[idx]
	}
	return LatencyStats{
		Count:  len(s),
		P50Us:  atNs(50) / 1000,
		P95Us:  atNs(95) / 1000,
		P99Us:  atNs(99) / 1000,
		MaxUs:  s[len(s)-1] / 1000,
		MeanUs: float64(sum) / float64(len(s)) / 1000,
	}
}
