package dual

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"gofs/internal/kv"
	"gofs/internal/model"
)

// Outbox 是切换代理的持久提交日志（事务性发件箱）。
//
// 每条客户端写在扇出到两个实例之前，先在这里分配全局单调 Seq 并追加到
// outbox.log（带 CRC 帧）。它有三个作用：
//  1. 全局版本序的唯一权威：两个副本按同一 Seq 做版本化 LWW；
//  2. 幂等锚点：相同 OpID 的客户端重试返回同一条规范记录与 Seq；
//  3. 故障恢复的重放源：副本缺失/落后时，对账器可据此（或对等副本）补齐。
//
// 刷盘采用与 kv.Store 相同的组提交策略：write 完成即对强杀可见（页缓存），
// 后台每 2ms fsync 一次；Close 时最终 fsync。
type Outbox struct {
	dir   string
	wal   *kv.WAL
	mu    sync.Mutex
	seq   uint64
	opRec map[string]kv.Record // OpID -> 规范记录
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

// NewOutbox 打开（或创建）dir/outbox.log 并重放，恢复 Seq 与 OpID 索引。
// baseSeq 用于衔接迁移前旧实例已占用的序号段（种子数据 Seq 1..baseSeq）。
func NewOutbox(dir string, baseSeq uint64) (*Outbox, error) {
	if dir == "" {
		return nil, model.ErrBadOption
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	w, err := kv.OpenWAL(filepath.Join(dir, "outbox.log"))
	if err != nil {
		return nil, err
	}
	o := &Outbox{
		dir:   dir,
		wal:   w,
		seq:   baseSeq,
		opRec: make(map[string]kv.Record),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	n, torn, err := w.ReplayPayloads(func(payload []byte) error {
		rec, derr := kv.DecodeRecord(payload)
		if derr != nil {
			return derr
		}
		if rec.Seq > o.seq {
			o.seq = rec.Seq
		}
		if rec.OpID != "" {
			o.opRec[rec.OpID] = rec
		}
		return nil
	})
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	if torn {
		if err := w.Reset(); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	_ = n
	go o.syncLoop()
	return o, nil
}

func (o *Outbox) syncLoop() {
	t := time.NewTicker(kv.DefaultSyncInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			_ = o.wal.Sync()
		case <-o.stop:
			close(o.done)
			return
		}
	}
}

// Assign 为写请求分配序号并持久化。若 OpID 已存在，返回之前的规范记录
// （客户端/上层重试幂等），不新增序号。
func (o *Outbox) Assign(rec kv.Record) (kv.Record, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec.OpID != "" {
		if canon, ok := o.opRec[rec.OpID]; ok {
			return canon, nil
		}
	}
	o.seq++
	rec.Seq = o.seq
	payload := kv.EncodeRecord(rec)
	if err := o.wal.Append(payload); err != nil {
		return kv.Record{}, err
	}
	if rec.OpID != "" {
		o.opRec[rec.OpID] = rec
	}
	return rec, nil
}

// AppendCommitted 登记一条「已有确定序号」的记录（迁移前旧实例的基线
// 存量/回填历史）。它不分配新序号，只追加到 outbox 并重建 OpID 索引，
// 使 outbox 成为覆盖整个迁移键空间（基线段 1..baseSeq + 切换段之后）
// 的权威折叠源。必须在创建 Proxy 之前/并发安全地调用。
func (o *Outbox) AppendCommitted(rec kv.Record) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec.Seq == 0 || rec.Key == "" {
		return model.ErrBadOption
	}
	payload := kv.EncodeRecord(rec)
	if err := o.wal.Append(payload); err != nil {
		return err
	}
	if rec.Seq > o.seq {
		o.seq = rec.Seq
	}
	if rec.OpID != "" {
		o.opRec[rec.OpID] = rec
	}
	return nil
}

// Seq 返回当前已分配的最高序号。
func (o *Outbox) Seq() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seq
}

// All 重放全部 outbox 记录（对账/校验用）。
func (o *Outbox) All() ([]kv.Record, error) {
	o.mu.Lock()
	path := o.wal.Name()
	o.mu.Unlock()
	w, err := kv.OpenWAL(path)
	if err != nil {
		return nil, err
	}
	defer w.Close()
	var out []kv.Record
	_, _, err = w.ReplayPayloads(func(p []byte) error {
		rec, derr := kv.DecodeRecord(p)
		if derr != nil {
			return derr
		}
		out = append(out, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Sync 强制刷盘。
func (o *Outbox) Sync() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.wal.Sync()
}

// Close 停止刷盘并关闭。
func (o *Outbox) Close() error {
	var err error
	o.once.Do(func() {
		close(o.stop)
		<-o.done
		o.mu.Lock()
		err = o.wal.Sync()
		if cerr := o.wal.Close(); err == nil {
			err = cerr
		}
		o.mu.Unlock()
	})
	return err
}
