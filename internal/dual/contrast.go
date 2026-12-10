package dual

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gofs/internal/kv"
)

// ContrastReport 是「同一事故日程 + 新方案」的对照实验结果。
type ContrastReport struct {
	Keys                 int   `json:"keys"`
	RaceKeys             int   `json:"raceKeys"`
	Writes               int   `json:"writes"`
	WriteErrors          int64 `json:"writeErrors"`
	MismatchAfterWindow  int   `json:"mismatchAfterWindow"`
	MismatchAfterRestart int   `json:"mismatchAfterRestart"`
	Converged            bool  `json:"converged"`
}

// RunFixedContrast 在与事故复现同构的「每键一次写 + 部分键并发双写竞争 +
// 链路丢包/延迟」日程下，运行版本化双写栈；随后强开两个 Store（模拟实例
// 重启重放 WAL），全程要求与 outbox 权威状态零分歧。
func RunFixedContrast(ctx context.Context, root string, keys, raceKeys int, seed int64) (*ContrastReport, error) {
	if keys <= 0 {
		keys = 2000
	}
	if raceKeys < 0 || raceKeys > keys {
		raceKeys = keys / 10
	}
	dirA := root + "/A"
	dirB := root + "/B"
	dirO := root + "/outbox"

	sa, err := kv.Open(dirA)
	if err != nil {
		return nil, err
	}
	sb, err := kv.Open(dirB)
	if err != nil {
		_ = sa.Close()
		return nil, err
	}
	la := NewLocalReplica("A", sa)
	lb := NewLocalReplica("B", sb)
	fa := NewFaultReplica(la, FaultPolicy{Seed: seed, DropRate: 0.03, DelayMax: 3 * time.Millisecond})
	fb := NewFaultReplica(lb, FaultPolicy{Seed: seed + 1, DropRate: 0.03, DelayMax: 3 * time.Millisecond})

	out, err := NewOutbox(dirO, 0)
	if err != nil {
		_ = sa.Close()
		_ = sb.Close()
		return nil, err
	}
	proxy := NewProxy(out, []Replica{fa, fb}, RetryConfig{
		WriteTimeout:   30 * time.Second,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
	})

	rep := &ContrastReport{Keys: keys, RaceKeys: raceKeys, Writes: keys + raceKeys}

	// 有界并发执行：每个键一个任务；竞争键在任务内并发发出 old/new 两次写。
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	addErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}
	for k := 0; k < keys; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			key := fmt.Sprintf("ckey-%06d", k)
			_, werr := proxy.Write(ctx, key, []byte(fmt.Sprintf("v-%d", k)), fmt.Sprintf("op-%d-base", k))
			if werr != nil {
				rep.WriteErrors++
				addErr(werr)
				return
			}
			if k < raceKeys {
				var rwg sync.WaitGroup
				rwg.Add(2)
				go func() {
					defer rwg.Done()
					if _, e := proxy.Write(ctx, key, []byte(fmt.Sprintf("old-%d", k)), fmt.Sprintf("op-%d-old", k)); e != nil {
						rep.WriteErrors++
						addErr(e)
					}
				}()
				go func() {
					defer rwg.Done()
					if _, e := proxy.Write(ctx, key, []byte(fmt.Sprintf("new-%d", k)), fmt.Sprintf("op-%d-new", k)); e != nil {
						rep.WriteErrors++
						addErr(e)
					}
				}()
				rwg.Wait()
			}
		}(k)
	}
	wg.Wait()
	if firstErr != nil {
		_ = out.Close()
		_ = sa.Close()
		_ = sb.Close()
		return rep, firstErr
	}

	if err := WaitConverged(ctx, proxy, 30*time.Second); err != nil {
		return rep, err
	}
	rc := NewReconciler(proxy, 0)
	if _, err := rc.Once(ctx); err != nil {
		return rep, err
	}
	if err := WaitConverged(ctx, proxy, 10*time.Second); err != nil {
		return rep, err
	}
	bad, _, err := VerifyAgainstOutbox(ctx, proxy)
	if err != nil {
		return rep, err
	}
	rep.MismatchAfterWindow = bad
	ok, _ := proxy.Converged(ctx)
	rep.Converged = ok

	// 模拟两个实例先后被强杀后重启：关闭并以同一数据目录重开 Store，
	// LocalReplica 换入新 Store（WAL+快照重放），再对账核对。
	if err := sa.Close(); err != nil {
		return rep, err
	}
	if err := sb.Close(); err != nil {
		return rep, err
	}
	sa2, err := kv.Open(dirA)
	if err != nil {
		return rep, err
	}
	sb2, err := kv.Open(dirB)
	if err != nil {
		_ = sa2.Close()
		return rep, err
	}
	la.Swap(sa2)
	lb.Swap(sb2)
	if _, err := rc.Once(ctx); err != nil {
		return rep, err
	}
	if err := WaitConverged(ctx, proxy, 10*time.Second); err != nil {
		return rep, err
	}
	bad2, _, err := VerifyAgainstOutbox(ctx, proxy)
	if err != nil {
		return rep, err
	}
	rep.MismatchAfterRestart = bad2

	_ = out.Close()
	_ = sa2.Close()
	_ = sb2.Close()
	return rep, nil
}
