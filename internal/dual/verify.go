package dual

import (
	"context"
	"errors"
	"strconv"
	"time"

	"gofs/internal/kv"
)

// ErrConvergeTimeout 表示在限定时间内副本状态未收敛。
var ErrConvergeTimeout = errors.New("dual: replicas did not converge in time")

// ExpectedState 是 outbox 提交日志折叠出的权威最终状态（每键最高 Seq）。
func ExpectedState(recs []kv.Record) map[string]kv.Version {
	m := make(map[string]kv.Version)
	for _, r := range recs {
		cur, ok := m[r.Key]
		if !ok || r.Seq > cur.Seq {
			m[r.Key] = kv.Version{Seq: r.Seq, OpID: r.OpID, Value: r.Value, Tombstone: r.Tombstone}
		}
	}
	return m
}

// VerifyAgainstOutbox 逐个副本全量扫描并与 outbox 权威折叠状态精确比对，
// 返回不一致的「副本×键」数量与明细键（两个副本都错则计 2）。
func VerifyAgainstOutbox(ctx context.Context, p *Proxy) (int, []string, error) {
	recs, err := p.out.All()
	if err != nil {
		return 0, nil, err
	}
	want := ExpectedState(recs)
	var badKeys []string
	bad := 0
	for _, r := range p.Replicas() {
		vs, err := r.Scan(ctx, "", "")
		if err != nil {
			return bad, badKeys, err
		}
		got := make(map[string]kv.Version, len(vs))
		for _, v := range vs {
			got[v.Key] = v
		}
		for key, w := range want {
			g, ok := got[key]
			if !ok {
				bad++
				badKeys = append(badKeys, r.ID()+":"+key+":missing")
				continue
			}
			if g.Seq != w.Seq || !equalVersion(g, w) {
				bad++
				badKeys = append(badKeys, r.ID()+":"+key+":seq"+strconv.FormatUint(g.Seq, 10)+"!="+strconv.FormatUint(w.Seq, 10))
			}
		}
		// 副本不应存在 outbox 中没有的键（防御性检查）。
		for key, g := range got {
			if _, ok := want[key]; !ok {
				bad++
				badKeys = append(badKeys, r.ID()+":"+key+":extra-seq"+strconv.FormatUint(g.Seq, 10))
			}
		}
	}
	return bad, badKeys, nil
}

// WaitConverged 轮询所有副本指纹一致，直到超时。
func WaitConverged(ctx context.Context, p *Proxy, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := p.Converged(ctx)
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrConvergeTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
