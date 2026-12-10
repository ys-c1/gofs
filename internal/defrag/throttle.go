package defrag

import (
	"context"
	"sort"
	"sync"
	"time"
)

// LatencyWindow 是一个线程安全的最近读延迟环形样本，用于自适应限速。
type LatencyWindow struct {
	mu      sync.Mutex
	samples []time.Duration
	cap     int
	pos     int
	full    bool
}

// NewLatencyWindow 建容量 cap 的窗口（<=0 取 256）。
func NewLatencyWindow(cap int) *LatencyWindow {
	if cap <= 0 {
		cap = 256
	}
	return &LatencyWindow{samples: make([]time.Duration, cap), cap: cap}
}

// Observe 追加一个样本。
func (w *LatencyWindow) Observe(d time.Duration) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.samples[w.pos] = d
	w.pos = (w.pos + 1) % w.cap
	if w.pos == 0 {
		w.full = true
	}
	w.mu.Unlock()
}

// Quantile 返回当前样本的分位数（0..1）。
func (w *LatencyWindow) Quantile(q float64) time.Duration {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	n := w.pos
	if w.full {
		n = w.cap
	}
	if n == 0 {
		w.mu.Unlock()
		return 0
	}
	cp := make([]time.Duration, n)
	if w.full {
		copy(cp, w.samples)
	} else {
		copy(cp, w.samples[:n])
	}
	w.mu.Unlock()
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(q * float64(n-1))
	return cp[idx]
}

// P99 是最近样本 p99。
func (w *LatencyWindow) P99() time.Duration { return w.Quantile(0.99) }

// Throttle 控制整理量子之间的退让节奏，并用前台读延迟做 AIMD 自适应：
//
//   - 最近 p99 超过 softP99（目标 12ms 门之下的软线，默认 8ms）：
//     退让间隔翻倍（上限 maxGap），把设备让给读；
//   - p99 低于 softP99 的一半且间隔大于 minGap：间隔减半（下限 minGap），
//     在不伤害读延迟的前提下尽快完成整理（保证耗时不超过基线 1.5 倍）。
//
// 真正的磁盘级排队效应由 LatencyModel 的离散事件仿真校准；Throttle 是
// 引擎在真实读路径上使用的同一套策略状态机。
type Throttle struct {
	mu sync.Mutex

	quantumUnits int64
	gap          time.Duration
	minGap       time.Duration
	maxGap       time.Duration
	softP99      time.Duration
	window       *LatencyWindow
	sleep        func(ctx context.Context, d time.Duration) error

	yields int64
}

// ThrottleConfig 是 Throttle 参数。
type ThrottleConfig struct {
	QuantumBytes int64 // 每个搬运量子的字节数（默认 1MiB）
	UnitBytes    int64 // 布局单位字节数
	Gap          time.Duration
	MinGap       time.Duration
	MaxGap       time.Duration
	SoftP99      time.Duration
	Window       *LatencyWindow
	// Sleeper 可注入；nil 用 time.Sleep（尊重 ctx 取消）。
	Sleeper func(ctx context.Context, d time.Duration) error
}

// NewThrottle 建限速器并应用默认值。
func NewThrottle(cfg ThrottleConfig) *Throttle {
	unit := cfg.UnitBytes
	if unit <= 0 {
		unit = 4096
	}
	qb := cfg.QuantumBytes
	if qb <= 0 {
		qb = 1 << 20
	}
	qUnits := qb / unit
	if qUnits < 1 {
		qUnits = 1
	}
	gap := cfg.Gap
	if gap < 0 {
		gap = 0
	}
	minGap := cfg.MinGap
	if minGap < 0 {
		minGap = 0
	}
	maxGap := cfg.MaxGap
	if maxGap <= 0 {
		maxGap = 2 * time.Millisecond
	}
	if gap > maxGap {
		gap = maxGap
	}
	soft := cfg.SoftP99
	if soft <= 0 {
		soft = 8 * time.Millisecond
	}
	w := cfg.Window
	if w == nil {
		w = NewLatencyWindow(256)
	}
	sleep := cfg.Sleeper
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				return ctx.Err()
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return &Throttle{
		quantumUnits: qUnits, gap: gap, minGap: minGap, maxGap: maxGap,
		softP99: soft, window: w, sleep: sleep,
	}
}

// QuantumUnits 返回每量子的布局单位数。
func (t *Throttle) QuantumUnits() int64 {
	if t == nil {
		return 1
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.quantumUnits
}

// ObserveRead 记录一次前台读延迟并驱动 AIMD 调整。
func (t *Throttle) ObserveRead(d time.Duration) {
	if t == nil || t.window == nil {
		return
	}
	t.window.Observe(d)
	t.mu.Lock()
	defer t.mu.Unlock()
	p99 := t.window.P99()
	if p99 > t.softP99 {
		t.gap *= 2
		if t.gap > t.maxGap {
			t.gap = t.maxGap
		}
	} else if p99 < t.softP99/2 && t.gap > t.minGap {
		t.gap /= 2
		if t.gap < t.minGap {
			t.gap = t.minGap
		}
	}
}

// CurrentGap 返回当前退让间隔。
func (t *Throttle) CurrentGap() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gap
}

// BeforeQuantum 在每个量子边界调用：按当前 gap 退让。
func (t *Throttle) BeforeQuantum(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	gap := t.gap
	sleep := t.sleep
	t.yields++
	t.mu.Unlock()
	if gap <= 0 {
		return ctx.Err()
	}
	return sleep(ctx, gap)
}

// YieldCount 返回退让次数。
func (t *Throttle) YieldCount() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.yields
}

// Window 返回延迟窗口。
func (t *Throttle) Window() *LatencyWindow { return t.window }
