// Package dual 实现单实例 -> 双实例双写的无停服迁移切换层。
//
// 关键机制见 proxy.go（全局序号 + 幂等重试扇出）、reconcile.go（反熵对账
// 与读修复）、fault.go（故障注入）、incident.go（0.3% 事故确定性复现）。
package dual

import (
	"context"
	"errors"
	"sync"

	"gofs/internal/kv"
)

// ErrFaultInjected 是故障注入链路主动制造的投递失败。
var ErrFaultInjected = errors.New("dual: fault injected")

// Digest 是一个副本在某个键区间上的状态指纹。
type Digest struct {
	Count    int    `json:"count"`
	Checksum uint64 `json:"checksum"`
	MaxSeq   uint64 `json:"maxSeq"`
}

// Replica 是一个双写副本的客户端抽象：可以是同进程 *kv.Store，
// 也可以是 loopback TCP 上的真实节点进程。
type Replica interface {
	// ID 返回副本标识（A/B/old/S）。
	ID() string
	// Put 投递一条版本化记录；Stale 表示版本规则判定为旧记录（幂等成功）。
	Put(ctx context.Context, rec kv.Record) (kv.ApplyOutcome, error)
	// Get 点查。
	Get(ctx context.Context, key string) (kv.Version, bool, error)
	// Scan 返回区间 [lo,hi) 的当前版本。
	Scan(ctx context.Context, lo, hi string) ([]kv.Version, error)
	// Digest 返回区间指纹。
	Digest(ctx context.Context, lo, hi string) (Digest, error)
	// Sync 强制落盘。
	Sync(ctx context.Context) error
	// Close 释放连接/存储。
	Close() error
}

// LocalReplica 把同进程的 *kv.Store 适配为 Replica；
// 内部 Store 可在「重启」演练时被 Swap 替换（同一数据目录重开）。
type LocalReplica struct {
	id string
	mu sync.RWMutex
	s  *kv.Store
}

// NewLocalReplica 包装一个 Store。
func NewLocalReplica(id string, s *kv.Store) *LocalReplica {
	return &LocalReplica{id: id, s: s}
}

// ID 实现 Replica。
func (r *LocalReplica) ID() string { return r.id }

// Store 返回当前底层 Store。
func (r *LocalReplica) Store() *kv.Store {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.s
}

// Swap 替换底层 Store（模拟实例重启），返回旧 Store 由调用方关闭。
func (r *LocalReplica) Swap(s *kv.Store) *kv.Store {
	r.mu.Lock()
	old := r.s
	r.s = s
	r.mu.Unlock()
	return old
}

// Put 实现 Replica。
func (r *LocalReplica) Put(_ context.Context, rec kv.Record) (kv.ApplyOutcome, error) {
	s := r.Store()
	return s.Apply(rec)
}

// Get 实现 Replica。
func (r *LocalReplica) Get(_ context.Context, key string) (kv.Version, bool, error) {
	v, ok := r.Store().Get(key)
	return v, ok, nil
}

// Scan 实现 Replica。
func (r *LocalReplica) Scan(_ context.Context, lo, hi string) ([]kv.Version, error) {
	return r.Store().Scan(lo, hi), nil
}

// Digest 实现 Replica。
func (r *LocalReplica) Digest(_ context.Context, lo, hi string) (Digest, error) {
	c, sum, max := r.Store().Digest(lo, hi)
	return Digest{Count: c, Checksum: sum, MaxSeq: max}, nil
}

// Sync 实现 Replica。
func (r *LocalReplica) Sync(_ context.Context) error { return r.Store().Sync() }

// Close 关闭底层 Store。
func (r *LocalReplica) Close() error { return r.Store().Close() }
