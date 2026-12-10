package dual

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/kv"
)

// ReconcileTimeout 是单轮对账（含修复投递重试）的上限，避免对持久错误
// 无限重试导致对账轮次挂死。
const ReconcileTimeout = 30 * time.Second

// RepairReport 是一轮对账的结果。
type RepairReport struct {
	Round        int           `json:"round"`
	DiffKeys     int           `json:"diffKeys"`
	RepairedKeys int           `json:"repairedKeys"`
	Pushed       int           `json:"pushed"`
	Duration     time.Duration `json:"durationNs"`
	Err          string        `json:"err,omitempty"`
}

// Reconciler 是后台反熵对账器：周期性全量扫描各副本，按全局 Seq 取最新
// 版本，把缺失/落后的记录幂等推送到所有不一致副本。
//
// 它是双写正确性的第二道防线：即使某次 Write 的重试在超时后放弃
// （本验收中不允许发生）、或实例重启期间出现缺口，对账也会把两边拉平。
type Reconciler struct {
	p        *Proxy
	interval time.Duration

	stop chan struct{}
	done chan struct{}

	round       atomic.Int64
	backlogHigh atomic.Int64 // 单轮发现差异键数的高水位
}

// NewReconciler 创建对账器。interval<=0 时使用 200ms。
func NewReconciler(p *Proxy, interval time.Duration) *Reconciler {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	return &Reconciler{p: p, interval: interval, stop: make(chan struct{}), done: make(chan struct{})}
}

// BacklogHighWater 返回单轮差异键数高水位。
func (r *Reconciler) BacklogHighWater() int { return int(r.backlogHigh.Load()) }

// Rounds 返回已执行轮数。
func (r *Reconciler) Rounds() int64 { return r.round.Load() }

// Start 启动后台轮询。
func (r *Reconciler) Start() { go r.loop() }

// Stop 停止后台轮询并等待退出。
func (r *Reconciler) Stop() {
	close(r.stop)
	<-r.done
}

func (r *Reconciler) loop() {
	defer close(r.done)
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), ReconcileTimeout)
			_, _ = r.Once(ctx)
			cancel()
		}
	}
}

// Once 执行一轮对账并返回报告。调用方传入的 ctx 会被加上 ReconcileTimeout
// 上限（若其截止时间更短则保留），保证单轮不会因持久故障永久挂起。
func (r *Reconciler) Once(ctx context.Context) (RepairReport, error) {
	start := time.Now()
	round := r.round.Add(1)
	rep := RepairReport{Round: int(round)}
	r.p.st.ReconcileRounds.Add(1)

	runCtx, cancel := context.WithTimeout(ctx, ReconcileTimeout)
	defer cancel()
	ctx = runCtx

	reps := r.p.Replicas()
	scans := make([][]kv.Version, len(reps))
	for i, rc := range reps {
		vs, err := rc.Scan(ctx, "", "")
		if err != nil {
			rep.Err = err.Error()
			rep.Duration = time.Since(start)
			return rep, err
		}
		scans[i] = vs
	}

	// 合并所有副本，取每个键的全局最新版本。
	latest := make(map[string]kv.Version)
	for _, vs := range scans {
		for _, v := range vs {
			if v.Key == "" {
				// 防御：任何扫描结果都不应出现无键版本（Scan 已以 map 键兜底）。
				continue
			}
			cur, ok := latest[v.Key]
			if !ok || v.Seq > cur.Seq {
				latest[v.Key] = v
			}
		}
	}

	// 逐副本找出与全局最新版本不一致的键并修复。
	diffSet := make(map[string]bool)
	type push struct {
		repIndex int
		rec      kv.Record
	}
	var pushes []push
	for i, vs := range scans {
		have := make(map[string]kv.Version, len(vs))
		for _, v := range vs {
			if v.Key != "" {
				have[v.Key] = v
			}
		}
		for key, want := range latest {
			got, ok := have[key]
			if ok && got.Seq == want.Seq && equalVersion(got, want) {
				continue
			}
			diffSet[key] = true
			pushes = append(pushes, push{repIndex: i, rec: kv.Record{
				Seq:       want.Seq,
				OpID:      want.OpID,
				Key:       key,
				Value:     append([]byte(nil), want.Value...),
				Tombstone: want.Tombstone,
			}})
		}
	}
	rep.DiffKeys = len(diffSet)
	if int64(rep.DiffKeys) > r.backlogHigh.Load() {
		r.backlogHigh.Store(int64(rep.DiffKeys))
	}

	// 并发推送；deliverRetry 自带幂等与退避，ctx 超时是最终边界。
	var wg sync.WaitGroup
	var pushed atomic.Int64
	errCh := make(chan error, len(pushes))
	for _, pu := range pushes {
		wg.Add(1)
		go func(pu push) {
			defer wg.Done()
			if err := r.p.deliverRetry(ctx, reps[pu.repIndex], pu.rec); err != nil {
				errCh <- err
				return
			}
			r.p.st.RepairPushed.Add(1)
			pushed.Add(1)
		}(pu)
	}
	wg.Wait()
	close(errCh)
	rep.Pushed = int(pushed.Load())

	for e := range errCh {
		rep.Err = e.Error()
		rep.Duration = time.Since(start)
		return rep, e
	}

	rep.RepairedKeys = len(diffSet)
	r.p.st.ReconcileRepaired.Add(int64(rep.RepairedKeys))
	rep.Duration = time.Since(start)
	return rep, nil
}

// equalVersion 比较两个版本的可见内容（Seq 相同但值不同也算不一致）。
func equalVersion(a, b kv.Version) bool {
	if a.Tombstone != b.Tombstone || a.OpID != b.OpID || len(a.Value) != len(b.Value) {
		return false
	}
	for i := range a.Value {
		if a.Value[i] != b.Value[i] {
			return false
		}
	}
	return true
}

// KeysSorted 返回 map 的有序键（报告/测试辅助）。
func KeysSorted(m map[string]kv.Version) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
