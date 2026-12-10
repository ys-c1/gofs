// Package blockfault 注入块损坏并提供有界重试的读取路径。
//
// 背景：块校验失败后直接返回错误会让整个文件不可读；无条件重试又会把
// p99 延迟从 3ms 抬到 260ms。本包给出的策略是：
//   - Device 按计划注入坏块与读延迟，校验失败只对当前副本报错；
//   - Reader 读取时按 副本 → 重试 顺序尝试，重试次数有上限（默认 2）；
//   - 单块损坏时从健康副本读到一致数据，所有副本都坏才明确返回错误；
//   - 延迟通过 Clock 计量，虚拟时钟下耗时完全可复现。
package blockfault

import (
	"errors"
	"hash/crc32"
	"sync"
	"time"

	"gofs/internal/model"
)

// Clock 抽象时间，测试用虚拟时钟，线上换成 RealClock。
type Clock interface {
	Now() time.Time
}

// RealClock 用墙上时间。
type RealClock struct{}

// Now 返回当前时间。
func (RealClock) Now() time.Time { return time.Now() }

// VirtualClock 是可手动推进的虚拟时钟。
type VirtualClock struct{ t time.Time }

// NewVirtualClock 从固定起点建虚拟时钟，保证测试耗时可复现。
func NewVirtualClock() *VirtualClock {
	return &VirtualClock{t: time.Unix(0, 0)}
}

// Now 返回虚拟当前时间。
func (c *VirtualClock) Now() time.Time { return c.t }

// Advance 推进虚拟时间。
func (c *VirtualClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// Plan 描述一次读取的注入行为：Corrupt 表示该次读出的块校验失败；
// Persistent 为 true 时该块在本计划之后持续损坏，用于模拟连续坏块。
type Plan struct {
	Corrupt    bool
	Persistent bool
	Latency    time.Duration
}

// Device 是可注入故障的单副本块设备，每块带 CRC 校验。
type Device struct {
	data    [][]byte
	sums    []uint32
	size    int
	plans   map[int][]Plan
	calls   map[int]int
	latency map[int]time.Duration
	clock   Clock
	mu      sync.Mutex
}

// NewDevice 建 blocks 块、每块 size 字节的设备。
func NewDevice(blocks, size int, clock Clock) *Device {
	if clock == nil {
		clock = RealClock{}
	}
	return &Device{
		data:    make([][]byte, blocks),
		sums:    make([]uint32, blocks),
		size:    size,
		plans:   map[int][]Plan{},
		calls:   map[int]int{},
		latency: map[int]time.Duration{},
		clock:   clock,
	}
}

// Write 写一块并记录校验和。
func (d *Device) Write(bno int, data []byte) error {
	if bno < 0 || bno >= len(d.data) {
		return model.ErrBadOption
	}
	if len(data) != d.size {
		return model.ErrBadOption
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.data[bno] = append([]byte(nil), data...)
	d.sums[bno] = crc32.ChecksumIEEE(data)
	return nil
}

// Inject 给 bno 的第 n 次读取（n 从 0 起）安排故障；未安排的读取保持正常。
func (d *Device) Inject(bno int, plans ...Plan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.plans[bno] = append([]Plan(nil), plans...)
	d.calls[bno] = 0
}

// InjectLatency 给某块的每次读取叠加固定延迟。
func (d *Device) InjectLatency(bno int, latency time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.latency[bno] = latency
}

// Read 读一块，按注入计划返回坏块错误或延迟。
func (d *Device) Read(bno int) ([]byte, error) {
	d.mu.Lock()
	if bno < 0 || bno >= len(d.data) || d.data[bno] == nil {
		d.mu.Unlock()
		return nil, model.ErrNotFound
	}
	n := d.calls[bno]
	d.calls[bno] = n + 1
	plans := d.plans[bno]
	var p Plan
	switch {
	case n < len(plans):
		p = plans[n]
	case len(plans) > 0 && plans[len(plans)-1].Persistent:
		// 末条计划标记持续，后续读取沿用末条行为。
		p = plans[len(plans)-1]
	}
	lat := d.latency[bno] + p.Latency
	data := append([]byte(nil), d.data[bno]...)
	sum := d.sums[bno]
	clock := d.clock
	d.mu.Unlock()

	if vc, ok := clock.(*VirtualClock); ok {
		if lat > 0 {
			vc.Advance(lat)
		}
	} else if lat > 0 {
		time.Sleep(lat)
	}
	if p.Corrupt {
		data[0] ^= 0xff
	}
	if crc32.ChecksumIEEE(data) != sum {
		return nil, model.ErrCorrupt
	}
	return data, nil
}

// Reader 在多个副本上做有界重试读取。
type Reader struct {
	devs      []*Device
	maxRetry  int
	clock     Clock
	mu        sync.Mutex
	latencies map[int][]time.Duration
	failures  map[int]int
	reqs      map[int]int
}

// ErrUnavailable 表示所有副本在重试预算内都读不出一致数据。
var ErrUnavailable = errors.New("所有副本均不可读")

// NewReader 建读取器。retry 是每个副本上的最大重试次数（总尝试 = retry+1）。
func NewReader(devs []*Device, retry int, clock Clock) *Reader {
	if retry < 0 {
		retry = 0
	}
	if clock == nil {
		clock = RealClock{}
	}
	return &Reader{
		devs:      append([]*Device(nil), devs...),
		maxRetry:  retry,
		clock:     clock,
		latencies: map[int][]time.Duration{},
		failures:  map[int]int{},
		reqs:      map[int]int{},
	}
}

// Read 按 副本 → 重试 顺序尝试。非损坏错误（如块不存在）不重试，立即返回。
func (r *Reader) Read(bno int) (data []byte, err error) {
	start := r.clock.Now()
	r.mu.Lock()
	r.reqs[bno]++
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.latencies[bno] = append(r.latencies[bno], r.clock.Now().Sub(start))
		if err != nil {
			r.failures[bno]++
		}
		r.mu.Unlock()
	}()

	for _, dev := range r.devs {
		for attempt := 0; attempt <= r.maxRetry; attempt++ {
			data, err = dev.Read(bno)
			if err == nil {
				return data, nil
			}
			if !errors.Is(err, model.ErrCorrupt) {
				return nil, err
			}
		}
	}
	return nil, ErrUnavailable
}

// Stats 是一块的读取统计。
type Stats struct {
	Requests int
	Failures int
	P99      time.Duration
}

// Stats 返回 bno 的请求数、失败数与 p99 延迟。
func (r *Reader) Stats(bno int) Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Stats{
		Requests: r.reqs[bno],
		Failures: r.failures[bno],
		P99:      percentile(r.latencies[bno], 0.99),
	}
}

// percentile 返回 p 分位延迟（最近秩法），无样本时为 0。
func percentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), samples...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j-1] > sorted[j]; j-- {
			sorted[j-1], sorted[j] = sorted[j], sorted[j-1]
		}
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
