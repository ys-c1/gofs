package dual

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/kv"
)

// RetryConfig 控制向单个副本的幂等投递重试。
type RetryConfig struct {
	// WriteTimeout 是一次客户端写在所有副本上完成的总超时。
	WriteTimeout time.Duration
	// InitialBackoff / MaxBackoff 是指数退避上下限。
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// MaxAttempts <=0 表示不限次数，直到 ctx/WriteTimeout 到期。
	MaxAttempts int
}

// DefaultRetry 给出覆盖「实例被强杀后数百毫秒重启」窗口的重试参数。
func DefaultRetry() RetryConfig {
	return RetryConfig{
		WriteTimeout:   15 * time.Second,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
	}
}

// Stats 记录切换层的运行指标（全部原子计数，可并发读取）。
type Stats struct {
	WriteCalls        atomic.Int64 // 客户端写最终成功数
	WriteErrors       atomic.Int64 // 客户端写最终失败数（阈值要求恒为 0）
	DeliveryAttempts  atomic.Int64 // 向副本发起的投递尝试（含重试）
	DeliveryErrors    atomic.Int64 // 传输层失败的投递尝试（杀实例窗口必然出现）
	StaleAcks         atomic.Int64 // 副本按版本规则丢弃的过期记录数
	ReadCalls         atomic.Int64
	ReadRepairs       atomic.Int64
	RepairPushed      atomic.Int64 // 对账/读修复推送给落后副本的记录数
	ReconcileRounds   atomic.Int64
	ReconcileRepaired atomic.Int64
}

// Snapshot 是 Stats 的普通值快照（用于报告）。
type StatsSnapshot struct {
	WriteCalls        int64 `json:"writeCalls"`
	WriteErrors       int64 `json:"writeErrors"`
	DeliveryAttempts  int64 `json:"deliveryAttempts"`
	DeliveryErrors    int64 `json:"deliveryErrors"`
	StaleAcks         int64 `json:"staleAcks"`
	ReadCalls         int64 `json:"readCalls"`
	ReadRepairs       int64 `json:"readRepairs"`
	RepairPushed      int64 `json:"repairPushed"`
	ReconcileRounds   int64 `json:"reconcileRounds"`
	ReconcileRepaired int64 `json:"reconcileRepaired"`
}

// Snapshot 返回计数快照。
func (st *Stats) Snapshot() StatsSnapshot {
	return StatsSnapshot{
		WriteCalls:        st.WriteCalls.Load(),
		WriteErrors:       st.WriteErrors.Load(),
		DeliveryAttempts:  st.DeliveryAttempts.Load(),
		DeliveryErrors:    st.DeliveryErrors.Load(),
		StaleAcks:         st.StaleAcks.Load(),
		ReadCalls:         st.ReadCalls.Load(),
		ReadRepairs:       st.ReadRepairs.Load(),
		RepairPushed:      st.RepairPushed.Load(),
		ReconcileRounds:   st.ReconcileRounds.Load(),
		ReconcileRepaired: st.ReconcileRepaired.Load(),
	}
}

// Proxy 是双写迁移切换代理：每条写先入 Outbox 取得全局 Seq，
// 再并发、幂等地投递到全部副本，并在失败时按指数退避重试。
type Proxy struct {
	out  *Outbox
	reps []Replica
	rc   RetryConfig
	st   Stats

	highMu sync.RWMutex
	high   map[string]uint64 // 每个键已分配的最高 Seq（读修复提示）
}

// NewProxy 创建代理。reps 通常为 [R1, R2]。
func NewProxy(out *Outbox, reps []Replica, rc RetryConfig) *Proxy {
	if rc.WriteTimeout <= 0 {
		rc = DefaultRetry()
	}
	p := &Proxy{out: out, reps: reps, rc: rc, high: make(map[string]uint64)}
	// 从 outbox 重建 high 水位。
	if recs, err := out.All(); err == nil {
		for _, r := range recs {
			p.highSet(r.Key, r.Seq)
		}
	}
	return p
}

// Stats 返回统计计数器。
func (p *Proxy) Stats() *Stats { return &p.st }

// Replicas 返回副本列表。
func (p *Proxy) Replicas() []Replica { return p.reps }

func (p *Proxy) highSet(key string, seq uint64) {
	p.highMu.Lock()
	if seq > p.high[key] {
		p.high[key] = seq
	}
	p.highMu.Unlock()
}

func (p *Proxy) highGet(key string) uint64 {
	p.highMu.RLock()
	defer p.highMu.RUnlock()
	return p.high[key]
}

// Admit 是迁移切换期的生产写路径（事务性发件箱模式）：记录在 Outbox
// 取得全局 Seq 并持久化后即向客户端确认；副本传播由 Dispatcher/对账器
// 异步、幂等、带重试地完成。客户端写失败只可能来自 Outbox 持久化失败
// （本验收中为 0）。返回的规范记录交给 DeliverAll/后台分发即可。
func (p *Proxy) Admit(key string, value []byte, opID string) (kv.Record, error) {
	rec := kv.Record{Key: key, Value: append([]byte(nil), value...), OpID: opID}
	canon, err := p.out.Assign(rec)
	if err != nil {
		p.st.WriteErrors.Add(1)
		return kv.Record{}, err
	}
	p.highSet(canon.Key, canon.Seq)
	return canon, nil
}

// Write 执行一次【严格同步】双写：先 Admit 取得全局 Seq，再并发投递到
// 全部副本并等待确认（含幂等重试）。任一副本在超时内未确认则返回错误
// 并计 WriteErrors；传输层瞬时错误被重试吸收，不计为客户端写失败。
// 正确性/杀实例演练使用这条最强路径。
func (p *Proxy) Write(ctx context.Context, key string, value []byte, opID string) (kv.Record, error) {
	canon, err := p.Admit(key, value, opID)
	if err != nil {
		return kv.Record{}, err
	}
	if err := p.DeliverAll(ctx, canon); err != nil {
		p.st.WriteErrors.Add(1)
		return canon, err
	}
	p.st.WriteCalls.Add(1)
	return canon, nil
}

// DeliverAll 并发把一条规范记录幂等投递到所有副本并等待全部成功。
func (p *Proxy) DeliverAll(ctx context.Context, rec kv.Record) error {
	callCtx, cancel := context.WithTimeout(ctx, p.rc.WriteTimeout)
	defer cancel()

	var wg sync.WaitGroup
	errs := make([]error, len(p.reps))
	for i, r := range p.reps {
		wg.Add(1)
		go func(i int, r Replica) {
			defer wg.Done()
			errs[i] = p.deliverRetry(callCtx, r, rec)
		}(i, r)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// deliverRetry 向单个副本幂等投递，直到成功或上下文超时。
func (p *Proxy) deliverRetry(ctx context.Context, r Replica, rec kv.Record) error {
	backoff := p.rc.InitialBackoff
	if backoff <= 0 {
		backoff = 5 * time.Millisecond
	}
	for attempt := 0; ; attempt++ {
		p.st.DeliveryAttempts.Add(1)
		outcome, err := r.Put(ctx, rec)
		if err == nil {
			if outcome == kv.Stale {
				p.st.StaleAcks.Add(1)
			}
			return nil
		}
		p.st.DeliveryErrors.Add(1)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.rc.MaxAttempts > 0 && attempt+1 >= p.rc.MaxAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = backoff * 2
		if p.rc.MaxBackoff > 0 && backoff > p.rc.MaxBackoff {
			backoff = p.rc.MaxBackoff
		}
	}
}

// Read 从主读副本（reps[0]，对应切换窗口仍在服务读流量的实例）点查；
// 若发现版本落后于代理已提交水位，触发单键读修复后重读。
func (p *Proxy) Read(ctx context.Context, key string) (kv.Version, bool, error) {
	p.st.ReadCalls.Add(1)
	primary := p.reps[0]
	v, ok, err := primary.Get(ctx, key)
	if err != nil {
		return kv.Version{}, false, err
	}
	if ok && v.Seq >= p.highGet(key) {
		return v, true, nil
	}
	// 主副本落后（例如该副本刚重启、对账尚未跑完）：读修复。
	p.st.ReadRepairs.Add(1)
	if rerr := p.RepairKey(ctx, key); rerr == nil {
		if v2, ok2, gerr := primary.Get(ctx, key); gerr == nil {
			return v2, ok2, nil
		}
	}
	return v, ok, nil
}

// RepairKey 找到该键的全局最新版本（优先 outbox 权威记录，其次各副本），
// 并把它幂等推送给所有副本。
func (p *Proxy) RepairKey(ctx context.Context, key string) error {
	best, found := p.bestVersion(ctx, key)
	if !found {
		return nil
	}
	rec := kv.Record{Seq: best.Seq, OpID: best.OpID, Key: key, Value: best.Value, Tombstone: best.Tombstone}
	for _, r := range p.reps {
		if err := p.deliverRetry(ctx, r, rec); err != nil {
			return err
		}
		p.st.RepairPushed.Add(1)
	}
	return nil
}

// bestVersion 在 outbox 与所有副本中取 Seq 最大的版本。
func (p *Proxy) bestVersion(ctx context.Context, key string) (kv.Version, bool) {
	var best kv.Version
	found := false
	consider := func(v kv.Version) {
		if !found || v.Seq > best.Seq {
			best = v
			found = true
		}
	}
	if recs, err := p.out.All(); err == nil {
		for _, r := range recs {
			if r.Key == key {
				consider(kv.Version{Seq: r.Seq, OpID: r.OpID, Value: r.Value, Tombstone: r.Tombstone})
			}
		}
	}
	for _, r := range p.reps {
		if v, ok, err := r.Get(ctx, key); err == nil && ok {
			consider(v)
		}
	}
	return best, found
}

// Converged 用指纹判断所有副本全量状态是否一致。
func (p *Proxy) Converged(ctx context.Context) (bool, error) {
	var d0 Digest
	for i, r := range p.reps {
		d, err := r.Digest(ctx, "", "")
		if err != nil {
			return false, err
		}
		if i == 0 {
			d0 = d
			continue
		}
		if d != d0 {
			return false, nil
		}
	}
	return true, nil
}
