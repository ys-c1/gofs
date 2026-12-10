package reserve

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// rsPercentileDurations 返回样本的 q 分位（q∈[0,1]），不修改原切片。
func rsPercentileDurations(samples []time.Duration, q float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), samples...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(q * float64(len(s)-1))
	return s[idx]
}

// rsNaiveReserve 复现事故中的错误实现：普通申请不扣预留（预留可被普通写入
// 吃光），监控 gauge 停在事故初始的“5% 可用”数字上不刷新。
type rsNaiveReserve struct {
	mu         sync.Mutex
	total      int64
	used       int64
	cachedFree int64
}

func rsNewNaiveReserve(total, freeAtStart int64) *rsNaiveReserve {
	return &rsNaiveReserve{total: total, used: total - freeAtStart, cachedFree: freeAtStart}
}

// take 是有缺陷的准入：普通与紧急都只看总空闲。
func (n *rsNaiveReserve) take(nBytes int64, _ bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if nBytes > n.total-n.used {
		return model.ErrNoSpace
	}
	n.used += nBytes
	return nil
}

func (n *rsNaiveReserve) actualFree() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.total - n.used
}

func (n *rsNaiveReserve) monitoredFree() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cachedFree
}

// TestIncidentNaiveReproduces300Failures 先在“错误实现”上复现事故：
// 5% 空闲（=预留量）时普通写入继续，把预留吃干；监控仍报初始值；
// 随后 300 次紧急写入全部失败。
func TestIncidentNaiveReproduces300Failures(t *testing.T) {
	const total, fivePct = int64(100_000), int64(5_000) // 缩比对应 240GB 盘 / 12GB
	n := rsNewNaiveReserve(total, fivePct)

	// 普通写入以每笔 100 字节把 5000 预留恰好吃光（50 笔）。
	for i := 0; i < 50; i++ {
		if err := n.take(100, false); err != nil {
			t.Fatalf("错误实现下普通写入不应被拦：%v", err)
		}
	}
	if got := n.actualFree(); got != 0 {
		t.Fatalf("预留应被吃光，实际空闲=%d", got)
	}
	if got := n.monitoredFree(); got != fivePct {
		t.Fatalf("陈旧监控仍报 %d，实际应为 0（对应“监控 12GB 与实际不符”）", got)
	}
	dev := float64(n.monitoredFree()-n.actualFree()) / float64(total) * 100
	if dev < 4.9 { // 监控偏差约 5% 总容量 / 100% 可用量
		t.Fatalf("监控偏差应被复现：%.2f%%", dev)
	}

	emergencyFailures := 0
	for i := 0; i < 300; i++ {
		if err := n.take(8, true); errors.Is(err, model.ErrNoSpace) {
			emergencyFailures++
		} else if err != nil {
			t.Fatalf("意外错误：%v", err)
		}
	}
	if emergencyFailures != 300 {
		t.Fatalf("事故复现要求紧急失败 300 次，实际 %d", emergencyFailures)
	}
	t.Logf("事故复现：naive 监控报 %d 字节、实际空闲 0；紧急失败 %d/300", n.monitoredFree(), emergencyFailures)
}

// TestIncidentFixedMeetsAllGates 在修复后的 Manager 上重放同一事故：
// 普通写入在 5% 边界全部被拒且不碰预留；300 次紧急写入全部成功；
// 监控读数与实际完全一致；写入内容读回一致；统计偏差为 0。
func TestIncidentFixedMeetsAllGates(t *testing.T) {
	const total, reserve = int64(100_000), int64(5_000)
	m, err := NewManager(total, reserve)
	if err != nil {
		t.Fatal(err)
	}
	mon := NewMonitor(m, 1024)

	// 先用普通写入把盘填到“只剩 5%”：普通上限 = total-reserve = 95000，
	// 这正是预留边界；95 个 1000 字节键恰好填满。
	prefill := bytes.Repeat([]byte("p"), 1000)
	for i := 0; i < 95; i++ {
		key := fmt.Sprintf("prefill-%02d", i)
		if err := m.Write(key, prefill, false); err != nil {
			t.Fatalf("边界内普通预填应成功（第 %d 个）：%v", i, err)
		}
	}
	rep := m.Snapshot()
	if rep.Used != 95_000 || rep.FreeNormal != 0 || rep.FreeCritical != reserve || rep.StoredBytes != 95_000 {
		t.Fatalf("5%% 边界状态不对：%+v", rep)
	}
	if o := mon.Observe(); o.DeviationPct() != 0 {
		t.Fatalf("监控偏差应为 0：%.4f%%", o.DeviationPct())
	}

	// 普通写入洪峰：500 笔 64B + 1 笔 4096B，必须全部 ErrNoSpace，
	// 且一笔都不能记账、不能落内容。
	for i := 0; i < 500; i++ {
		err := m.Write(fmt.Sprintf("normal-spam-%d", i), make([]byte, 64), false)
		if !errors.Is(err, model.ErrNoSpace) {
			t.Fatalf("边界上普通写入必须被拒，第 %d 笔 err=%v", i, err)
		}
	}
	if err := m.Write("normal-big", make([]byte, 4096), false); !errors.Is(err, model.ErrNoSpace) {
		t.Fatalf("大额普通写入必须被拒：%v", err)
	}
	rep = m.Snapshot()
	if rep.Used != 95_000 || rep.FreeCritical != reserve || m.Len() != 95 {
		t.Fatalf("普通洪峰后预留被触动或产生垃圾键：%+v len=%d", rep, m.Len())
	}

	// 300 次紧急写入：每笔 8 字节，共 2400 <= 预留 5000，必须 0 失败，
	// 且每笔都能原样读回。
	for i := 0; i < 300; i++ {
		key := fmt.Sprintf("emergency-%04d", i)
		payload := []byte(fmt.Sprintf("EMG-%04d", i))
		if err := m.Write(key, payload, true); err != nil {
			t.Fatalf("第 %d 次紧急写入不应失败：%v", i, err)
		}
		got, err := m.Read(key)
		if err != nil {
			t.Fatalf("紧急写入后读取失败 %s：%v", key, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("读回不一致 %s：want %q got %q", key, payload, got)
		}
	}
	c := m.Stats().Counters()
	if c.CriticalWrites != 300 || c.CriticalRejected != 0 {
		t.Fatalf("紧急计数不对：%+v", c)
	}
	if c.NormalRejected != 501 {
		t.Fatalf("普通拒绝计数应为 501：%d", c.NormalRejected)
	}
	rep = m.Snapshot()
	if rep.Used != 97_400 || rep.FreeCritical != 2_600 {
		t.Fatalf("紧急写入后空间不对：%+v", rep)
	}
	if err := m.Verify(); err != nil {
		t.Fatalf("记账与内容不一致：%v", err)
	}

	// 监控在整个过程中的所有读数偏差都必须 <= 1%（本实现恒为 0）。
	maxDev := 0.0
	for _, o := range mon.History() {
		if d := o.DeviationPct(); d > maxDev {
			maxDev = d
		}
	}
	if maxDev > 1.0 {
		t.Fatalf("统计偏差 %.3f%% 超过 1%%", maxDev)
	}
	t.Logf("修复重放：普通拒绝 501 笔且预留完好；紧急 300/300 成功；监控最大偏差 %.4f%%；读回全一致", maxDev)
}

// TestNormalAdmissionExactUnderConcurrency 用 16 个 goroutine 抢 1 字节
// 普通分配：普通容量恰好 total-reserve=900，成功数必须精确等于 900，
// 与调度时序无关；随后 100 笔 1 字节紧急写入必须全部成功（预留完好）。
func TestNormalAdmissionExactUnderConcurrency(t *testing.T) {
	const total, reserve = int64(1000), int64(100)
	m, err := NewManager(total, reserve)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 16
	var normalOK atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			i := 0
			for {
				key := fmt.Sprintf("n-%d-%d", w, i)
				err := m.Write(key, []byte("N"), false)
				if errors.Is(err, model.ErrNoSpace) {
					return
				}
				if err != nil {
					t.Errorf("普通写入意外错误：%v", err)
					return
				}
				normalOK.Add(1)
				i++
			}
		}(w)
	}
	wg.Wait()
	if got := normalOK.Load(); got != 900 {
		t.Fatalf("并发普通成功数必须精确为 900（不得动用 100 预留）：%d", got)
	}
	rep := m.Snapshot()
	if rep.Used != 900 || rep.FreeNormal != 0 || rep.FreeCritical != 100 {
		t.Fatalf("普通抢完后的空间状态不对：%+v", rep)
	}

	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("c-%03d", i)
		if err := m.Write(key, []byte("C"), true); err != nil {
			t.Fatalf("预留内第 %d 笔紧急写入失败：%v", i, err)
		}
	}
	rep = m.Snapshot()
	if rep.Used != 1000 || rep.FreeCritical != 0 || rep.StoredBytes != 1000 {
		t.Fatalf("紧急用完预留后状态不对：%+v", rep)
	}
	if err := m.Verify(); err != nil {
		t.Fatal(err)
	}
	// 全部 1000 个键读回一致。
	for _, k := range m.Keys() {
		got, err := m.Read(k)
		if err != nil {
			t.Fatalf("读 %s 失败：%v", k, err)
		}
		want := byte('N')
		if k[0] == 'c' {
			want = 'C'
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s 读回错误：%q", k, got)
		}
	}
}

// TestConcurrentMixedWritesObservation 混合普通/紧急写入 + 并发采样监控：
// 每次 Space 报告内部记账与内容字节必须一致；全部写入后逐键读回一致。
func TestConcurrentMixedWritesObservation(t *testing.T) {
	const workers, perWorker = 16, 250
	m, err := NewManager(64<<20, 8<<20) // 64MiB 容量 / 8MiB 预留，远大于 workload
	if err != nil {
		t.Fatal(err)
	}
	mon := NewMonitor(m, 8192)

	stop := make(chan struct{})
	var samplerWG sync.WaitGroup
	var inconsistent atomic.Int64
	var obsCount atomic.Int64
	for s := 0; s < 4; s++ {
		samplerWG.Add(1)
		go func() {
			defer samplerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				o := mon.Observe().Space
				obsCount.Add(1)
				if o.Used != o.StoredBytes || o.FreeCritical != o.Total-o.Used || o.FreeNormal != rsMaxInt64(0, o.Total-o.Used-o.Reserved) {
					inconsistent.Add(1)
				}
			}
		}()
	}

	var writeWG sync.WaitGroup
	var writeErrors, mismatches atomic.Int64
	for w := 0; w < workers; w++ {
		writeWG.Add(1)
		go func(w int) {
			defer writeWG.Done()
			for i := 0; i < perWorker; i++ {
				key := fmt.Sprintf("w-%d-%d", w, i)
				size := 16 + (i*7+w*3)%240 // 16..255 字节
				payload := make([]byte, size)
				for j := range payload {
					payload[j] = byte((w*31 + i*17 + j*7) & 0xff)
				}
				critical := i%7 == 0
				if err := m.Write(key, payload, critical); err != nil {
					writeErrors.Add(1)
					t.Errorf("并发写入 %s 失败：%v", key, err)
					return
				}
				got, err := m.Read(key)
				if err != nil || !bytes.Equal(got, payload) {
					mismatches.Add(1)
					t.Errorf("写入后读回不一致 %s：err=%v equal=%v", key, err, err == nil && bytes.Equal(got, payload))
				}
			}
		}(w)
	}
	writeWG.Wait()
	close(stop)
	samplerWG.Wait()

	if writeErrors.Load() != 0 || mismatches.Load() != 0 {
		t.Fatalf("writeErrors=%d mismatches=%d", writeErrors.Load(), mismatches.Load())
	}
	if inconsistent.Load() != 0 {
		t.Fatalf("并发观测出现 %d 次记账/内容不一致", inconsistent.Load())
	}
	if obsCount.Load() == 0 {
		t.Fatal("采样器没有采集到任何读数")
	}
	if err := m.Verify(); err != nil {
		t.Fatalf("最终校验失败：%v", err)
	}
	// 全量再扫一遍，独立重算每个键的内容。
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			key := fmt.Sprintf("w-%d-%d", w, i)
			size := 16 + (i*7+w*3)%240
			want := make([]byte, size)
			for j := range want {
				want[j] = byte((w*31 + i*17 + j*7) & 0xff)
			}
			got, err := m.Read(key)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("最终全量校验 %s 失败：%v", key, err)
			}
		}
	}
	c := m.Stats().Counters()
	if c.NormalWrites+c.CriticalWrites != workers*perWorker {
		t.Fatalf("成功写入计数应为 %d：%+v", workers*perWorker, c)
	}
	t.Logf("并发混合负载：%d 笔写入 + %d 次监控采样，错误/不一致/观测矛盾均为 0", workers*perWorker, obsCount.Load())
}

func rsMaxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// TestOverwriteReadAfterWrite 同一键反复覆写（增长/收缩交替）：
// 每次读回必须是最新值，记账按净增量变化且始终等于内容字节和。
func TestOverwriteReadAfterWrite(t *testing.T) {
	m, err := NewManager(1<<20, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	key := "hot-key"
	versions := [][]byte{
		[]byte("v1"),
		bytes.Repeat([]byte("A"), 1000),
		[]byte("v3-shrink"),
		bytes.Repeat([]byte("B"), 50_000),
		[]byte("final"),
	}
	var prev int64
	for i, v := range versions {
		critical := i == len(versions)-1
		if err := m.Write(key, v, critical); err != nil {
			t.Fatalf("第 %d 次覆写失败：%v", i, err)
		}
		got, err := m.Read(key)
		if err != nil || !bytes.Equal(got, v) {
			t.Fatalf("第 %d 版读回不一致：%v", i, err)
		}
		rep := m.Snapshot()
		if rep.Used != rep.StoredBytes || rep.StoredBytes != int64(len(v)) {
			t.Fatalf("第 %d 版后记账漂移：used=%d stored=%d want=%d", i, rep.Used, rep.StoredBytes, len(v))
		}
		prev = rep.Used
	}
	if prev != int64(len(versions[len(versions)-1])) {
		t.Fatalf("最终占用应为最后一版大小：%d", prev)
	}
	if !m.Delete(key) {
		t.Fatal("删除应返回 true")
	}
	if _, err := m.Read(key); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("删除后读取应 ErrNotFound：%v", err)
	}
	if m.Delete(key) {
		t.Fatal("重复删除应返回 false")
	}
	if err := m.Verify(); err != nil {
		t.Fatal(err)
	}
}

// TestBoundaryOnePercentSoak 只剩 1% 空闲的边界上长期 churn：
// 普通写入始终被拒、紧急写入“写-读-删”循环不退化，延迟不超 8ms，
// 结束后记账精确回到基线；末批延迟相对首批无数量级退化。
func TestBoundaryOnePercentSoak(t *testing.T) {
	const total, reserve = int64(1_000_000), int64(10_000) // 1% 边界：FreeCritical=R=1%T
	m, err := NewManager(total, reserve)
	if err != nil {
		t.Fatal(err)
	}
	mon := NewMonitor(m, 2048)

	// 基线：普通预填到 Used=990000，即 FreeCritical=10000=1%、FreeNormal=0。
	base := bytes.Repeat([]byte("b"), 1000)
	for i := 0; i < 990; i++ {
		if err := m.Write(fmt.Sprintf("base-%03d", i), base, false); err != nil {
			t.Fatalf("基线预填失败 %d：%v", i, err)
		}
	}
	if rep := m.Snapshot(); rep.Used != 990_000 || rep.FreeCritical != 10_000 || rep.FreeNormal != 0 {
		t.Fatalf("1%% 边界基线不对：%+v", rep)
	}

	const workers, cyclesPerWorker = 12, 250
	var wg sync.WaitGroup
	var latMu sync.Mutex
	var allLat []time.Duration
	var rejected atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, cyclesPerWorker)
			for c := 0; c < cyclesPerWorker; c++ {
				key := fmt.Sprintf("soak-%d-%d", w, c)
				payload := []byte(fmt.Sprintf("soak-record-%d-%04d", w, c)) // 18~19B
				start := time.Now()
				if err := m.Write(key, payload, true); err != nil {
					t.Errorf("边界 churn 紧急写入失败 %s：%v", key, err)
					return
				}
				local = append(local, time.Since(start))
				got, err := m.Read(key)
				if err != nil || !bytes.Equal(got, payload) {
					t.Errorf("soak 读回不一致 %s：%v", key, err)
					return
				}
				if !m.Delete(key) {
					t.Errorf("soak 删除失败 %s", key)
					return
				}
				// 同一节拍试探普通写入：边界上必须一直被拒且不改变状态。
				err = m.Write(fmt.Sprintf("soak-normal-%d-%d", w, c), make([]byte, 32), false)
				if errors.Is(err, model.ErrNoSpace) {
					rejected.Add(1)
				} else {
					t.Errorf("1%% 边界普通写入必须被拒：%v", err)
					return
				}
			}
			latMu.Lock()
			allLat = append(allLat, local...)
			latMu.Unlock()
		}(w)
	}
	wg.Wait()

	totalCycles := workers * cyclesPerWorker
	if rejected.Load() != int64(totalCycles) {
		t.Fatalf("普通试探拒绝数应为 %d：%d", totalCycles, rejected.Load())
	}
	if err := m.Verify(); err != nil {
		t.Fatalf("soak 后记账漂移：%v", err)
	}
	rep := m.Snapshot()
	if rep.Used != 990_000 || rep.StoredBytes != 990_000 || rep.FreeCritical != 10_000 || m.Len() != 990 {
		t.Fatalf("soak 后未回到基线：%+v len=%d", rep, m.Len())
	}

	// 延迟门禁：整体 p99 必须 <= 8ms；首批与末批 p50 不得有数量级退化。
	if p99 := rsPercentileDurations(allLat, 0.99); p99 > 8*time.Millisecond {
		t.Fatalf("soak 写入 p99=%v 超过 8ms", p99)
	}
	firstN := len(allLat) / 4
	firstP50 := rsPercentileDurations(allLat[:firstN], 0.50)
	lastP50 := rsPercentileDurations(allLat[len(allLat)-firstN:], 0.50)
	lastP99 := rsPercentileDurations(allLat[len(allLat)-firstN:], 0.99)
	if lastP99 > 8*time.Millisecond {
		t.Fatalf("末批 p99=%v 超过 8ms", lastP99)
	}
	if firstP50 > 0 && lastP50 > firstP50*100 {
		t.Fatalf("长期运行延迟退化：首批 p50=%v 末批 p50=%v", firstP50, lastP50)
	}
	t.Logf("1%% 边界 soak：%d 轮写-读-删 + %d 次普通拒绝；p50=%v p99=%v max=%v；首批 p50=%v 末批 p50=%v/末批p99=%v",
		totalCycles, totalCycles,
		rsPercentileDurations(allLat, 0.50), rsPercentileDurations(allLat, 0.99), rsPercentileDurations(allLat, 1.0),
		firstP50, lastP50, lastP99)

	// 边界上再来 300 笔紧急写入（每笔 32B，共 9600 <= 预留 10000），必须 0 失败。
	for i := 0; i < 300; i++ {
		key := fmt.Sprintf("boundary-emg-%03d", i)
		payload := bytes.Repeat([]byte{byte(i)}, 32)
		if err := m.Write(key, payload, true); err != nil {
			t.Fatalf("1%% 边界第 %d 笔紧急写入失败：%v", i, err)
		}
		got, _ := m.Read(key)
		if !bytes.Equal(got, payload) {
			t.Fatalf("边界紧急写入读回不一致 %d", i)
		}
	}
	rep = m.Snapshot()
	if rep.FreeCritical != 400 { // 10000 - 9600
		t.Fatalf("300 笔边界紧急写入后预留余量应为 400：%+v", rep)
	}
	for i := 0; i < 300; i++ {
		m.Delete(fmt.Sprintf("boundary-emg-%03d", i))
	}
	rep = m.Snapshot()
	if rep.Used != 990_000 || m.Len() != 990 {
		t.Fatalf("边界紧急批次删除后应回到基线：%+v len=%d", rep, m.Len())
	}
	if o := mon.Observe(); o.DeviationPct() > 1.0 {
		t.Fatalf("边界 soak 监控偏差超 1%%：%.3f%%", o.DeviationPct())
	}
}

// TestLatencyBudget8ms 20000 笔并发写入的端到端延迟：精确样本 p99 与
// 直方图的超 8ms 计数都必须满足 SLA。
func TestLatencyBudget8ms(t *testing.T) {
	const workers, perWorker = 8, 2500
	m, err := NewManager(64<<20, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var latMu sync.Mutex
	var samples []time.Duration
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, perWorker)
			payload := bytes.Repeat([]byte("x"), 64)
			for i := 0; i < perWorker; i++ {
				key := fmt.Sprintf("lat-%d-%d", w, i)
				start := time.Now()
				if err := m.Write(key, payload, false); err != nil {
					t.Errorf("延迟测试写入失败：%v", err)
					return
				}
				local = append(local, time.Since(start))
			}
			latMu.Lock()
			samples = append(samples, local...)
			latMu.Unlock()
		}(w)
	}
	wg.Wait()
	if len(samples) != workers*perWorker {
		t.Fatalf("样本数不对：%d", len(samples))
	}
	p50 := rsPercentileDurations(samples, 0.50)
	p99 := rsPercentileDurations(samples, 0.99)
	maxD := rsPercentileDurations(samples, 1.0)
	var over8 int64
	for _, d := range samples {
		if d > 8*time.Millisecond {
			over8++
		}
	}
	rep := m.Stats().Latency()
	t.Logf("写入延迟 n=%d p50=%v p99=%v max=%v 超8ms样本=%d（直方图 Over8ms=%d）",
		len(samples), p50, p99, maxD, over8, rep.Over8ms)
	if p99 > 8*time.Millisecond {
		t.Fatalf("p99=%v 超过 8ms SLA", p99)
	}
	if over8 != 0 {
		t.Fatalf("有 %d 笔写入延迟超过 8ms（max=%v）", over8, maxD)
	}
}

// TestPoolConcurrentDirect 直接对 Pool 做并发 1 字节普通申请：
// 普通容量 9000，成功总数必须精确为 9000。
func TestPoolConcurrentDirect(t *testing.T) {
	p, err := New(10_000, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 16
	var ok atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if err := p.Take(1, false); err != nil {
					return
				}
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 9000 {
		t.Fatalf("Pool 并发普通成功数应为 9000：%d", ok.Load())
	}
	snap := p.Snapshot()
	if snap.Used != 9000 || snap.FreeNormal != 0 || snap.FreeCritical != 1000 {
		t.Fatalf("Pool 快照不对：%+v", snap)
	}
	p.Release(9000)
	if p.FreeNormal() != 9000 || p.FreeCritical() != 10_000 {
		t.Fatalf("全部归还后可用应恢复：normal=%d critical=%d", p.FreeNormal(), p.FreeCritical())
	}
}

// TestManagerValidation 覆盖参数与缺失路径。
func TestManagerValidation(t *testing.T) {
	if _, err := NewManager(0, 0); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("非法容量应 ErrBadOption：%v", err)
	}
	if _, err := NewManager(10, 20); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("预留超容量应 ErrBadOption：%v", err)
	}
	m, err := NewManager(100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Write("", []byte("x"), false); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("空键应报错：%v", err)
	}
	if err := m.Write("k", nil, false); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("空载荷应报错：%v", err)
	}
	if _, err := m.Read("missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("缺失键应 ErrNotFound：%v", err)
	}
	if m.Delete("missing") {
		t.Fatal("删除缺失键应返回 false")
	}
	if err := m.Write("k", []byte("abc"), false); err != nil {
		t.Fatal(err)
	}
	// 返回的副本与内部存储隔离。
	v, _ := m.Read("k")
	v[0] = 'Z'
	v2, _ := m.Read("k")
	if string(v2) != "abc" {
		t.Fatalf("读取副本被篡改影响存储：%q", v2)
	}
}
