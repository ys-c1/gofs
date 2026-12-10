package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/dual"
	"gofs/internal/kv"
)

// runPerf 在已经启动的节点之外，另起 1 个单实例基线节点与 2 个双写节点，
// 用相同负载规格对比吞吐与读 p99。
//
// 性能节点的数据目录优先放在 tmpfs(/dev/shm)：验收是单机仿真，三个进程
// 共置同一块（可能是 WSL2 虚拟磁盘）会让双写拓扑的多 WAL/fsync 产生
// 单实例没有的磁盘竞争，从而低估真实跨机双写的吞吐；tmpfs 上测量的是
// RPC/编排/内存引擎这一数据面本身。正确性与杀进程恢复仍在普通磁盘目录验证。
func runPerf(ctx context.Context, exe, root, logDir string, prof Profile, seed int64) (*PerfReport, error) {
	pRoot := perfDataRoot(root)
	_ = os.MkdirAll(pRoot, 0o755)

	// ---- 单实例基线 ----
	solo, err := startNodeProcess(exe, "S", pRoot, logDir, prof.PerfWorkers)
	if err != nil {
		return nil, fmt.Errorf("start solo node: %w", err)
	}
	defer solo.stop()

	// 预热（连接池/组提交/页缓存）。
	if _, _, err := measureDirectPuts(ctx, solo.client, prof.PerfWrites/10, prof.PerfWorkers, "warm-s", prof.ValueBytes); err != nil {
		return nil, fmt.Errorf("solo warmup: %w", err)
	}
	singleOps, singleWriteH, err := measureDirectPuts(ctx, solo.client, prof.PerfWrites, prof.PerfWorkers, "ps", prof.ValueBytes)
	if err != nil {
		return nil, fmt.Errorf("solo puts: %w", err)
	}
	singleReadH := measureReads(ctx, solo.client, prof.PerfReadSamples, prof.PerfWorkers, prof.PerfWrites, "ps", seed+101)

	// 基线测量完成后立即关停基线节点，避免其后台 fsync 与 CPU 占用干扰双写测量。
	solo.stop()

	// ---- 双写拓扑（两个全新节点 + 新 outbox + 代理） ----
	d1, err := startNodeProcess(exe, "P1", pRoot, logDir, prof.PerfWorkers)
	if err != nil {
		return nil, fmt.Errorf("start dual P1: %w", err)
	}
	defer d1.stop()
	d2, err := startNodeProcess(exe, "P2", pRoot, logDir, prof.PerfWorkers)
	if err != nil {
		return nil, fmt.Errorf("start dual P2: %w", err)
	}
	defer d2.stop()
	out2, err := dual.NewOutbox(filepath.Join(pRoot, "outbox"), 0)
	if err != nil {
		return nil, err
	}
	defer out2.Close()
	proxy2 := dual.NewProxy(out2, []dual.Replica{d1.client, d2.client}, dual.RetryConfig{
		WriteTimeout:   30 * time.Second,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
	})
	// 预热。
	if _, _, warmErrs, werr := measureProxyPuts(ctx, proxy2, prof.PerfWrites/10, prof.PerfWorkers, "warm-d", prof.ValueBytes); werr != nil || warmErrs != 0 {
		return nil, fmt.Errorf("dual warmup failed: err=%v errors=%d", werr, warmErrs)
	}
	dualOps, dualWriteH, dualErrs, err := measureProxyPuts(ctx, proxy2, prof.PerfWrites, prof.PerfWorkers, "pd", prof.ValueBytes)
	if err != nil {
		return nil, fmt.Errorf("dual puts: %w", err)
	}
	if dualErrs != 0 {
		return nil, fmt.Errorf("dual writes had %d client errors", dualErrs)
	}
	dualReadH := measureReads(ctx, d1.client, prof.PerfReadSamples, prof.PerfWorkers, prof.PerfWrites, "pd", seed+202)

	// ---- 生产迁移写路径：Outbox 准入即确认 + 后台幂等扇出 ----
	admitOps, admitH, dispatchErrs, admitErr := measureAdmitPath(ctx, proxy2, prof, "ad")
	if admitErr != nil {
		return nil, fmt.Errorf("admit path: %w", admitErr)
	}

	perf := &PerfReport{
		Profile:          prof.Name,
		Writes:           prof.PerfWrites,
		Workers:          prof.PerfWorkers,
		ValueBytes:       prof.ValueBytes,
		SingleOpsPerS:    singleOps,
		SingleWriteLat:   singleWriteH.StatsUs(),
		SingleReadLat:    singleReadH.StatsUs(),
		DualOpsPerS:      dualOps,
		DualWriteLat:     dualWriteH.StatsUs(),
		DualReadLat:      dualReadH.StatsUs(),
		StrictRatio:      dualOps / singleOps,
		DualAdmitOpsPerS: admitOps,
		AdmitLat:         admitH.StatsUs(),
		AdmitRatio:       admitOps / singleOps,
		DispatchErrors:   dispatchErrs,
		ReadP99GateUs:    10_000,
	}
	return perf, nil
}

// measureAdmitPath 度量事务性发件箱模式的切换写路径：
// W 个客户端 worker 并发 Admit（Outbox 全局序号 + 持久化），记录经有界
// 缓冲交给 D 个后台分发器幂等扇出到两个副本；计时只覆盖客户端准入段，
// 结束后等待分发排空并与 Outbox 权威状态核对，保证异步传播不丢、不分叉。
func measureAdmitPath(ctx context.Context, p *dual.Proxy, prof Profile, prefix string) (float64, *dual.Histogram, int64, error) {
	const dispatchers = 16
	ch := make(chan kv.Record, prof.PerfWrites)
	var dwg sync.WaitGroup
	var derrs atomic.Int64
	for d := 0; d < dispatchers; d++ {
		dwg.Add(1)
		go func() {
			defer dwg.Done()
			for rec := range ch {
				if err := p.DeliverAll(ctx, rec); err != nil {
					derrs.Add(1)
				}
			}
		}()
	}

	h := dual.NewHistogram()
	var counter atomic.Uint64
	admitWorkers := prof.PerfWorkers
	jobs := make(chan struct{}, admitWorkers*2)
	var wg sync.WaitGroup
	var admitErrs atomic.Int64
	val := make([]byte, prof.ValueBytes)
	for i := range val {
		val[i] = byte('c' + (i % 26))
	}
	for w := 0; w < admitWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				idx := counter.Add(1) - 1
				key := fmt.Sprintf("%s-%08d", prefix, idx)
				opID := fmt.Sprintf("%s-op-%08d", prefix, idx)
				t0 := time.Now()
				canon, err := p.Admit(key, val, opID)
				h.Record(time.Since(t0).Nanoseconds())
				if err != nil {
					admitErrs.Add(1)
					continue
				}
				ch <- canon
			}
		}()
	}
	t0 := time.Now()
	for i := 0; i < prof.PerfWrites; i++ {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(t0)
	admitOps := float64(prof.PerfWrites) / elapsed.Seconds()

	close(ch)
	dwg.Wait()

	if admitErrs.Load() != 0 {
		return admitOps, h, derrs.Load(), fmt.Errorf("admit errors=%d", admitErrs.Load())
	}
	if derrs.Load() != 0 {
		return admitOps, h, derrs.Load(), fmt.Errorf("dispatch errors=%d", derrs.Load())
	}
	if err := dual.WaitConverged(ctx, p, 30*time.Second); err != nil {
		return admitOps, h, derrs.Load(), err
	}
	bad, _, err := dual.VerifyAgainstOutbox(ctx, p)
	if err != nil {
		return admitOps, h, derrs.Load(), err
	}
	if bad != 0 {
		return admitOps, h, derrs.Load(), fmt.Errorf("admit path divergence=%d", bad)
	}
	return admitOps, h, derrs.Load(), nil
}

// perfDataRoot 选择性能基准的数据目录：优先 /dev/shm 下的 tmpfs，
// 不可用时回退到 workdir/perf。
func perfDataRoot(root string) string {
	if d, err := os.MkdirTemp("/dev/shm", "gofs-dual-perf-*"); err == nil {
		return d
	}
	return filepath.Join(root, "perf")
}

// runBench 是独立 `dualwrite bench` 入口。
func runBench(args []string) int {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	jsonPath := fs.String("json", "artifacts/dualwrite-migration/bench.json", "基准结果 JSON 路径")
	workdir := fs.String("workdir", "", "工作目录（默认临时目录）")
	writes := fs.Int("writes", 30000, "每侧写入数")
	workers := fs.Int("workers", 64, "并发 worker 数")
	reads := fs.Int("reads", 3000, "读采样数")
	quick := fs.Bool("quick", false, "小规模 profile")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	prof := fullProfile()
	if *quick {
		prof = quickProfile()
	}
	prof.PerfWrites = *writes
	prof.PerfWorkers = *workers
	prof.PerfReadSamples = *reads

	root := *workdir
	if root == "" {
		d, err := os.MkdirTemp("", "dualwrite-bench-*")
		if err != nil {
			fmt.Fprintln(os.Stderr, "mk temp:", err)
			return 1
		}
		root = d
	} else {
		_ = os.MkdirAll(root, 0o755)
	}
	logDir := filepath.Join(root, "logs")
	_ = os.MkdirAll(logDir, 0o755)
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "executable:", err)
		return 1
	}
	ctx := context.Background()
	perf, err := runPerf(ctx, exe, root, logDir, prof, 20261210)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench failed:", err)
		return 1
	}
	b, _ := json.MarshalIndent(perf, "", "  ")
	if dir := filepath.Dir(*jsonPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	if err := os.WriteFile(*jsonPath, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write bench json:", err)
		return 1
	}
	fmt.Printf("single 同步写 %.0f ops/s (write p99 %dus, read p99 %dus)\n",
		perf.SingleOpsPerS, perf.SingleWriteLat.P99Us, perf.SingleReadLat.P99Us)
	fmt.Printf("dual 严格双ack %.0f ops/s (strictRatio %.3f, write p99 %dus, read p99 %dus)\n",
		perf.DualOpsPerS, perf.StrictRatio, perf.DualWriteLat.P99Us, perf.DualReadLat.P99Us)
	fmt.Printf("dual 切换准入+后台扇出 %.0f ops/s (admitRatio %.3f, admit p99 %dus, dispatchErrs=%d)\n",
		perf.DualAdmitOpsPerS, perf.AdmitRatio, perf.AdmitLat.P99Us, perf.DispatchErrors)
	fmt.Println("written:", *jsonPath)
	if perf.AdmitRatio < 0.70 || perf.DispatchErrors != 0 || perf.DualReadLat.P99Us > 10_000 {
		return 1
	}
	return 0
}
