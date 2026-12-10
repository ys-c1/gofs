package dual

import (
	"context"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/kv"
)

// FaultPolicy 描述链路故障注入策略（在 Replica 包装层实现）。
type FaultPolicy struct {
	Seed     int64         // 随机种子（固定则可复现）
	DropRate float64       // Put 调用在到达内层副本前直接失败的概率（请求未发出，重试安全）
	DelayMin time.Duration // 每次 Put 前随机延迟下界
	DelayMax time.Duration // 每次 Put 前随机延迟上界（制造跨请求到达乱序）
}

// FaultReplica 包装一个 Replica，按策略注入丢请求/延迟。
// 它不改变存储语义：版本化 + 幂等重试保证这些故障只造成重试与对账流量，
// 不造成最终分叉。
type FaultReplica struct {
	inner Replica
	pol   FaultPolicy

	rngMu  sync.Mutex
	rng    *rand.Rand
	calls  atomic.Int64
	drops  atomic.Int64
	delays atomic.Int64
}

// NewFaultReplica 包装内层副本。
func NewFaultReplica(inner Replica, pol FaultPolicy) *FaultReplica {
	return &FaultReplica{inner: inner, pol: pol, rng: rand.New(rand.NewSource(pol.Seed))}
}

// Calls/Drops/Delays 返回注入计数。
func (f *FaultReplica) Calls() int64  { return f.calls.Load() }
func (f *FaultReplica) Drops() int64  { return f.drops.Load() }
func (f *FaultReplica) Delays() int64 { return f.delays.Load() }

func (f *FaultReplica) randFloat() float64 {
	f.rngMu.Lock()
	defer f.rngMu.Unlock()
	return f.rng.Float64()
}

func (f *FaultReplica) randDuration(min, max time.Duration) time.Duration {
	if max <= min {
		return min
	}
	f.rngMu.Lock()
	v := f.rng.Int63n(int64(max - min + 1))
	f.rngMu.Unlock()
	return min + time.Duration(v)
}

// ID 实现 Replica。
func (f *FaultReplica) ID() string { return "fault:" + f.inner.ID() }

// Put 实现 Replica：先按策略延迟/丢请求，再透传。
func (f *FaultReplica) Put(ctx context.Context, rec kv.Record) (kv.ApplyOutcome, error) {
	f.calls.Add(1)
	if f.pol.DelayMax > 0 {
		d := f.randDuration(f.pol.DelayMin, f.pol.DelayMax)
		if d > 0 {
			f.delays.Add(1)
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
	}
	if f.pol.DropRate > 0 && f.randFloat() < f.pol.DropRate {
		f.drops.Add(1)
		return 0, ErrFaultInjected
	}
	return f.inner.Put(ctx, rec)
}

// Get/Scan/Digest/Sync/Close 直接透传（读路径不注入，保证 p99 测量真实）。
func (f *FaultReplica) Get(ctx context.Context, key string) (kv.Version, bool, error) {
	return f.inner.Get(ctx, key)
}
func (f *FaultReplica) Scan(ctx context.Context, lo, hi string) ([]kv.Version, error) {
	return f.inner.Scan(ctx, lo, hi)
}
func (f *FaultReplica) Digest(ctx context.Context, lo, hi string) (Digest, error) {
	return f.inner.Digest(ctx, lo, hi)
}
func (f *FaultReplica) Sync(ctx context.Context) error { return f.inner.Sync(ctx) }
func (f *FaultReplica) Close() error                   { return f.inner.Close() }
