package quota

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

func TestChargeRelease(t *testing.T) {
	m := New()
	_ = m.SetLimit("/a", 100)
	if err := m.Charge("/a", 60); err != nil {
		t.Fatal(err)
	}
	if err := m.Charge("/a", 60); err != model.ErrNoSpace {
		t.Fatalf("超额应报错：%v", err)
	}
	if m.Used("/a") != 60 {
		t.Fatalf("超额不应记账：%d", m.Used("/a"))
	}
	m.Release("/a", 100)
	if m.Used("/a") != 0 {
		t.Fatalf("归还后应为 0：%d", m.Used("/a"))
	}
	_ = m.SetLimit("/b", 0)
	if err := m.Charge("/b", 1<<40); err != nil {
		t.Fatalf("不限量应通过：%v", err)
	}
}

// 被拒绝的写入绝不记账：还原“拒绝后仍有 300 次写入被记账”的事故场景。
func TestRejectedWritesNeverCharged(t *testing.T) {
	m := New()
	limit := int64(100)
	_ = m.SetLimit("/d", limit)
	if err := m.Charge("/d", limit); err != nil {
		t.Fatal(err)
	}
	before := m.Used("/d")
	for i := 0; i < 300; i++ {
		if err := m.Charge("/d", 1); err != model.ErrNoSpace {
			t.Fatalf("第 %d 次写入应被拒绝：%v", i, err)
		}
	}
	if got := m.Used("/d"); got != before {
		t.Fatalf("300 次拒绝后用量不应变化：before=%d after=%d", before, got)
	}
	st := m.Stats("/d")
	if st.Accepted != 1 || st.Rejected != 300 || st.Requests != 301 {
		t.Fatalf("统计不符：%+v", st)
	}
}

// 失败率统计必须与实际结果一致，且 accepted+rejected == requests。
func TestStatsMatchActualOutcomes(t *testing.T) {
	m := New()
	limit := int64(100)
	_ = m.SetLimit("/d", limit)
	charges := []int64{60, 30, 20, 5, 1, 10}
	wantAccepted, wantRejected := 0, 0
	for _, n := range charges {
		if m.Charge("/d", n) == nil {
			wantAccepted++
		} else {
			wantRejected++
		}
	}
	st := m.Stats("/d")
	if st.Accepted != int64(wantAccepted) || st.Rejected != int64(wantRejected) {
		t.Fatalf("统计与实际不符：%+v want a=%d r=%d", st, wantAccepted, wantRejected)
	}
	if st.Requests != st.Accepted+st.Rejected {
		t.Fatalf("请求数不等于成功+拒绝：%+v", st)
	}
	wantRate := float64(wantRejected) / float64(len(charges))
	gotRate := float64(st.Rejected) / float64(st.Requests)
	if gotRate != wantRate {
		t.Fatalf("失败率不一致：got=%f want=%f", gotRate, wantRate)
	}
}

// 参数非法不计入任何统计。
func TestBadArgsNotCounted(t *testing.T) {
	m := New()
	if err := m.Charge("", 10); err != model.ErrBadOption {
		t.Fatalf("空目录应报错：%v", err)
	}
	if err := m.Charge("/d", -1); err != model.ErrNoSpace && err != model.ErrBadOption {
		t.Fatalf("负数应报参数错：%v", err)
	}
	if err := m.SetLimit("", 10); err != model.ErrBadOption {
		t.Fatalf("空目录限额应报错：%v", err)
	}
	if err := m.SetLimit("/d", -1); err != model.ErrBadOption {
		t.Fatalf("负限额应报错：%v", err)
	}
	if st := m.Stats("/d"); st != (Stats{}) {
		t.Fatalf("非法调用不应产生统计：%+v", st)
	}
}

// 并发写入时用量绝不超限：还原“100GB 限额到 118GB 才拦截”的竞态。
func TestConcurrentNoOverLimit(t *testing.T) {
	const (
		gb        = int64(1) << 30
		limit     = 100 * gb
		workers   = 32
		perWorker = 20000
	)
	m := New()
	if err := m.SetLimit("/big", limit); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	// 采样 goroutine：全程观察用量，任何时刻都不得超限。
	// sampleDone 只由主测试关闭，goroutine 内部只退出。
	sampleDone := make(chan struct{})
	go func() {
		for {
			select {
			case <-sampleDone:
				return
			default:
			}
			if used := m.Used("/big"); used > limit {
				t.Errorf("用量超限：%d > %d", used, limit)
				return
			}
		}
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewSource(time.Now().UnixNano()))
			for i := 0; i < perWorker; i++ {
				n := int64(1+r.Intn(256)) * mb()
				if err := m.Charge("/big", n); err == nil {
					// 成功后随机归还一部分，制造限额边界交错。
					if r.Intn(2) == 0 {
						m.Release("/big", n)
					}
				}
			}
		}()
	}
	wg.Wait()
	close(sampleDone)

	if used := m.Used("/big"); used > limit {
		t.Fatalf("最终用量超限：%d > %d", used, limit)
	}
	st := m.Stats("/big")
	if st.Requests != st.Accepted+st.Rejected {
		t.Fatalf("统计不平：%+v", st)
	}
	if st.Rejected == 0 {
		t.Fatal("限额应触发过拒绝")
	}
}

func mb() int64 { return int64(1) << 20 }

// 归还后 1 秒内可再次写入。
func TestReleaseAllowsWriteWithinOneSecond(t *testing.T) {
	m := New()
	limit := int64(100)
	_ = m.SetLimit("/d", limit)
	if err := m.Charge("/d", limit); err != nil {
		t.Fatal(err)
	}
	if err := m.Charge("/d", 1); err != model.ErrNoSpace {
		t.Fatalf("应先被拒绝：%v", err)
	}
	start := time.Now()
	m.Release("/d", 1)
	err := m.Charge("/d", 1)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("归还后恢复写入耗时 %v，超过 1s", elapsed)
	}
	if err != nil {
		t.Fatalf("归还后应能立即写入：%v", err)
	}
}

// 单次记账更新耗时不超过 1ms。
func TestChargeLatencyUnder1ms(t *testing.T) {
	m := New()
	_ = m.SetLimit("/d", 0) // 不限量，避免拒绝路径干扰
	const n = 10000
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := m.Charge("/d", 1); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > time.Millisecond {
			t.Fatalf("第 %d 次记账耗时 %v，超过 1ms", i, d)
		}
	}
}

// 长期并发交错：独立账本逐笔核对，记账偏差为 0（要求不超过 1MB），
// 统计与测试侧计数完全一致；配合 `go test -race` 检测数据竞争。
func TestLongRunInterleavedConsistency(t *testing.T) {
	const (
		limit   = int64(1) << 30
		workers = 8
		rounds  = 20000
		dirs    = 4
	)
	m := New()
	for d := 0; d < dirs; d++ {
		_ = m.SetLimit(dirName(d), limit)
	}

	type ledger struct {
		mu       sync.Mutex
		used     int64
		accepted int64
		rejected int64
	}
	ledgers := make([]*ledger, dirs)
	for i := range ledgers {
		ledgers[i] = &ledger{}
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < rounds; i++ {
				d := r.Intn(dirs)
				dir := dirName(d)
				n := int64(1 + r.Intn(4096))
				led := ledgers[d]
				if m.Charge(dir, n) == nil {
					led.mu.Lock()
					led.used += n
					led.accepted++
					led.mu.Unlock()
					// 约一半概率归还，保持长期运行不触顶。
					if r.Intn(2) == 0 {
						m.Release(dir, n)
						led.mu.Lock()
						led.used -= n
						led.mu.Unlock()
					}
				} else {
					led.mu.Lock()
					led.rejected++
					led.mu.Unlock()
				}
			}
		}(int64(w)*1000 + 7)
	}
	wg.Wait()

	for d := 0; d < dirs; d++ {
		dir := dirName(d)
		led := ledgers[d]
		led.mu.Lock()
		wantUsed, wantAcc, wantRej := led.used, led.accepted, led.rejected
		led.mu.Unlock()

		if got := m.Used(dir); got != wantUsed {
			t.Fatalf("%s 记账偏差 %d 字节（要求 ≤1MB）", dir, got-wantUsed)
		}
		st := m.Stats(dir)
		if st.Accepted != wantAcc || st.Rejected != wantRej {
			t.Fatalf("%s 统计与实际不一致：mgr=%+v ledger(a=%d r=%d)",
				dir, st, wantAcc, wantRej)
		}
		if st.Requests != st.Accepted+st.Rejected {
			t.Fatalf("%s 统计不平：%+v", dir, st)
		}
		if m.Used(dir) > limit {
			t.Fatalf("%s 用量超限：%d > %d", dir, m.Used(dir), limit)
		}
	}
}

func dirName(d int) string {
	return string(rune('a' + d))
}

// 下调限额至当前用量之下：已有用量保留，新写入被拒绝，归还后恢复。
func TestLowerLimitBelowUsed(t *testing.T) {
	m := New()
	_ = m.SetLimit("/d", 100)
	if err := m.Charge("/d", 80); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLimit("/d", 50); err != nil {
		t.Fatal(err)
	}
	if m.Limit("/d") != 50 || m.Used("/d") != 80 {
		t.Fatalf("下调限额不应改动用量：limit=%d used=%d", m.Limit("/d"), m.Used("/d"))
	}
	if err := m.Charge("/d", 1); err != model.ErrNoSpace {
		t.Fatalf("用量高于新限额时应拒绝：%v", err)
	}
	m.Release("/d", 40)
	if err := m.Charge("/d", 5); err != nil {
		t.Fatalf("归还到限额内应恢复：%v", err)
	}
}

// Release 对未知目录与过量归还是安全的。
func TestReleaseUnknownAndOverRelease(t *testing.T) {
	m := New()
	m.Release("/nope", 10) // 不应 panic
	_ = m.SetLimit("/d", 100)
	_ = m.Charge("/d", 30)
	m.Release("/d", 999)
	if got := m.Used("/d"); got != 0 {
		t.Fatalf("过量归还应钳为 0：%d", got)
	}
	m.Release("/d", 0)
}

func BenchmarkCharge(b *testing.B) {
	m := New()
	_ = m.SetLimit("/d", 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := m.Charge("/d", 1); err != nil {
			b.Fatal(err)
		}
	}
}
