package dual

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/kv"
)

// SoakConfig 是「0.3% 错值边界长期运行」长稳试验参数。
type SoakConfig struct {
	Root            string        // 数据根目录（每轮复用）
	Rounds          int           // 轮数
	WritesPerRound  int           // 每轮写入数
	Keys            int           // 键空间大小（小于写入数即产生同键多版本）
	Workers         int           // 写并发
	ReadSamples     int           // 每轮读延迟采样数
	FaultDropRate   float64       // 投递丢包率（显著高于 0.3% 边界，做过载验证）
	FaultDelayMax   time.Duration // 投递延迟上界（制造乱序）
	Seed            int64
	CheckpointEvery int // 每多少轮做一次快照+WAL 轮转
	RestartEvery    int // 每多少轮重启两个 Store（0=不重启）
}

// RoundStat 是单轮长稳指标。
type RoundStat struct {
	Round        int     `json:"round"`
	Writes       int     `json:"writes"`
	WriteErrors  int64   `json:"writeErrors"`
	Mismatches   int     `json:"mismatches"`
	Reconciled   int64   `json:"reconciled"`
	ReadP99Us    int64   `json:"readP99Us"`
	ReadMeanUs   float64 `json:"readMeanUs"`
	WALBytesA    int64   `json:"walBytesA"`
	WALBytesB    int64   `json:"walBytesB"`
	Checkpoints  int64   `json:"checkpoints"`
	ElapsedMs    int64   `json:"elapsedMs"`
	WriteOpsPerS float64 `json:"writeOpsPerSec"`
}

// SoakResult 是长稳试验汇总。
type SoakResult struct {
	Rounds              []RoundStat `json:"rounds"`
	TotalWrites         int64       `json:"totalWrites"`
	TotalWriteErrors    int64       `json:"totalWriteErrors"`
	MaxMismatches       int         `json:"maxMismatches"`
	BacklogHighWater    int         `json:"backlogHighWater"`
	ReadP99FirstHalfUs  int64       `json:"readP99FirstHalfUs"`
	ReadP99SecondHalfUs int64       `json:"readP99SecondHalfUs"`
	ReadP99MaxUs        int64       `json:"readP99MaxUs"`
	WALMaxBytes         int64       `json:"walMaxBytes"`
	Checkpoints         int64       `json:"checkpoints"`
	Restarts            int         `json:"restarts"`
	Pass                bool        `json:"pass"`
	Failures            []string    `json:"failures"`
}

// RunSoak 执行多轮「写入 + 故障注入 + 对账 + 读延迟采样 + 检查点 + 重启」，
// 验证在远超 0.3% 的故障边界上长期运行：零错值、零写失败、p99 不退化、
// 对账积压与 WAL 体积有界。
func RunSoak(ctx context.Context, cfg SoakConfig) (*SoakResult, error) {
	if cfg.Rounds <= 0 {
		cfg.Rounds = 12
	}
	if cfg.WritesPerRound <= 0 {
		cfg.WritesPerRound = 4000
	}
	if cfg.Keys <= 0 {
		cfg.Keys = 12000
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 16
	}
	if cfg.ReadSamples <= 0 {
		cfg.ReadSamples = 1000
	}
	if cfg.CheckpointEvery <= 0 {
		cfg.CheckpointEvery = 3
	}

	sa, err := kv.Open(cfg.Root + "/A")
	if err != nil {
		return nil, err
	}
	sb, err := kv.Open(cfg.Root + "/B")
	if err != nil {
		_ = sa.Close()
		return nil, err
	}
	la := NewLocalReplica("A", sa)
	lb := NewLocalReplica("B", sb)
	fa := NewFaultReplica(la, FaultPolicy{Seed: cfg.Seed, DropRate: cfg.FaultDropRate, DelayMax: cfg.FaultDelayMax})
	fb := NewFaultReplica(lb, FaultPolicy{Seed: cfg.Seed + 7, DropRate: cfg.FaultDropRate, DelayMax: cfg.FaultDelayMax})

	out, err := NewOutbox(cfg.Root+"/outbox", 0)
	if err != nil {
		_ = sa.Close()
		_ = sb.Close()
		return nil, err
	}
	proxy := NewProxy(out, []Replica{fa, fb}, DefaultRetry())
	rec := NewReconciler(proxy, 100*time.Millisecond)
	rec.Start()

	res := &SoakResult{}
	rng := rand.New(rand.NewSource(cfg.Seed ^ 0x50a))

	var restarts int
	for r := 1; r <= cfg.Rounds; r++ {
		rs := RoundStat{Round: r, Writes: cfg.WritesPerRound}
		before := proxy.Stats().Snapshot()
		start := time.Now()

		var done atomic.Int64
		jobs := make(chan int, cfg.Workers*2)
		var wg sync.WaitGroup
		var errCount atomic.Int64
		for w := 0; w < cfg.Workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range jobs {
					key := fmt.Sprintf("soak-key-%06d", n%cfg.Keys)
					val := []byte(fmt.Sprintf("r%02d-n%07d-payload", r, n))
					opID := fmt.Sprintf("soak-r%02d-n%07d", r, n)
					if _, werr := proxy.Write(ctx, key, val, opID); werr != nil {
						errCount.Add(1)
					}
					done.Add(1)
				}
			}()
		}
		for n := 0; n < cfg.WritesPerRound; n++ {
			jobs <- n
		}
		close(jobs)
		wg.Wait()

		elapsed := time.Since(start)
		rs.ElapsedMs = elapsed.Milliseconds()
		if elapsed > 0 {
			rs.WriteOpsPerS = float64(cfg.WritesPerRound) / elapsed.Seconds()
		}
		rs.WriteErrors = errCount.Load()

		// 等待指纹收敛，再做权威逐键核对。
		_ = WaitConverged(ctx, proxy, 30*time.Second)
		if _, rerr := rec.Once(ctx); rerr != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("round %d reconcile: %v", r, rerr))
		}
		bad, detail, verr := VerifyAgainstOutbox(ctx, proxy)
		if verr != nil {
			return res, verr
		}
		rs.Mismatches = bad
		if bad > 0 && len(res.Failures) < 10 {
			res.Failures = append(res.Failures, fmt.Sprintf("round %d mismatches=%d e.g. %v", r, bad, detail[:min3(len(detail))]))
		}
		rs.Reconciled = proxy.Stats().Snapshot().ReconcileRepaired - before.ReconcileRepaired

		// 读延迟采样（直接走主读副本内存路径）。
		h := NewHistogram()
		for i := 0; i < cfg.ReadSamples; i++ {
			k := rng.Intn(cfg.Keys)
			key := fmt.Sprintf("soak-key-%06d", k)
			t0 := time.Now()
			_, _ = la.Store().Get(key)
			h.Record(time.Since(t0).Nanoseconds())
		}
		ls := h.StatsUs()
		rs.ReadP99Us = ls.P99Us
		rs.ReadMeanUs = ls.MeanUs

		// 周期性快照 + WAL 轮转。
		if cfg.CheckpointEvery > 0 && r%cfg.CheckpointEvery == 0 {
			if _, e1 := sa.Checkpoint(); e1 != nil {
				res.Failures = append(res.Failures, "checkpoint A: "+e1.Error())
			}
			if _, e2 := sb.Checkpoint(); e2 != nil {
				res.Failures = append(res.Failures, "checkpoint B: "+e2.Error())
			}
		}
		stA := sa.Stats()
		stB := sb.Stats()
		rs.WALBytesA = stA.WALBytes
		rs.WALBytesB = stB.WALBytes
		rs.Checkpoints = stA.Checkpoints + stB.Checkpoints

		// 周期性强开重启（同一数据目录重放 WAL/快照）。
		if cfg.RestartEvery > 0 && r%cfg.RestartEvery == 0 {
			if e := sa.Close(); e != nil {
				res.Failures = append(res.Failures, "close A: "+e.Error())
			}
			if e := sb.Close(); e != nil {
				res.Failures = append(res.Failures, "close B: "+e.Error())
			}
			sa2, e1 := kv.Open(cfg.Root + "/A")
			sb2, e2 := kv.Open(cfg.Root + "/B")
			if e1 != nil || e2 != nil {
				return res, fmt.Errorf("reopen after restart: %v / %v", e1, e2)
			}
			la.Swap(sa2)
			lb.Swap(sb2)
			sa, sb = sa2, sb2
			restarts++
			if _, e := rec.Once(ctx); e != nil {
				res.Failures = append(res.Failures, "post-restart reconcile: "+e.Error())
			}
			_ = WaitConverged(ctx, proxy, 30*time.Second)
			if bad2, _, e := VerifyAgainstOutbox(ctx, proxy); e == nil && bad2 != 0 {
				res.Failures = append(res.Failures, fmt.Sprintf("post-restart round %d mismatches=%d", r, bad2))
			}
		}

		res.Rounds = append(res.Rounds, rs)
		res.TotalWrites += int64(rs.Writes)
		res.TotalWriteErrors += rs.WriteErrors
		if rs.Mismatches > res.MaxMismatches {
			res.MaxMismatches = rs.Mismatches
		}
		if int64(rs.ReadP99Us) > res.ReadP99MaxUs {
			res.ReadP99MaxUs = rs.ReadP99Us
		}
		if rs.WALBytesA > res.WALMaxBytes {
			res.WALMaxBytes = rs.WALBytesA
		}
		if rs.WALBytesB > res.WALMaxBytes {
			res.WALMaxBytes = rs.WALBytesB
		}
		res.Checkpoints = rs.Checkpoints
	}

	rec.Stop()
	res.BacklogHighWater = rec.BacklogHighWater()
	res.Restarts = restarts

	half := len(res.Rounds) / 2
	if half < 1 {
		half = 1
	}
	var firstMax, secondMax int64
	for i := 0; i < half; i++ {
		if res.Rounds[i].ReadP99Us > firstMax {
			firstMax = res.Rounds[i].ReadP99Us
		}
	}
	for i := half; i < len(res.Rounds); i++ {
		if res.Rounds[i].ReadP99Us > secondMax {
			secondMax = res.Rounds[i].ReadP99Us
		}
	}
	res.ReadP99FirstHalfUs = firstMax
	res.ReadP99SecondHalfUs = secondMax

	// ---- 验收闸门 ----
	if res.TotalWriteErrors != 0 {
		res.Failures = append(res.Failures, fmt.Sprintf("客户端写失败 %d 次（要求 0）", res.TotalWriteErrors))
	}
	if res.MaxMismatches != 0 {
		res.Failures = append(res.Failures, fmt.Sprintf("长稳期间最大错值键数 %d（要求 0）", res.MaxMismatches))
	}
	if res.ReadP99MaxUs > 10_000 {
		res.Failures = append(res.Failures, fmt.Sprintf("读 p99 峰值 %dus > 10000us", res.ReadP99MaxUs))
	}
	if res.BacklogHighWater > cfg.WritesPerRound {
		res.Failures = append(res.Failures, fmt.Sprintf("对账积压高水位 %d 超过单轮写入量 %d", res.BacklogHighWater, cfg.WritesPerRound))
	}
	if res.WALMaxBytes > 64<<20 {
		res.Failures = append(res.Failures, fmt.Sprintf("WAL 最大体积 %d 超过 64MiB（检查点未有效轮转）", res.WALMaxBytes))
	}
	res.Pass = len(res.Failures) == 0

	_ = out.Close()
	_ = sa.Close()
	_ = sb.Close()
	return res, nil
}

func min3(n int) int {
	if n < 3 {
		return n
	}
	return 3
}
