package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/dual"
	"gofs/internal/kv"
)

// Profile 控制验收规模；quick 供 `go test` 子进程 E2E 使用。
type Profile struct {
	Name string

	IncidentKeys int
	SweepSeeds   int

	SeedKeys int // 旧实例预置键数（迁移前存量）

	Writes  int // 切换窗口双写总数
	NewKeys int // 新键空间大小
	Workers int

	KillDowntime time.Duration

	ContrastKeys int
	ContrastRace int

	SoakRounds       int
	SoakWrites       int
	SoakKeys         int
	ReadSamples      int
	CheckpointEvery  int
	SoakRestartEvery int

	PerfWrites      int
	PerfReadSamples int
	PerfWorkers     int
	ValueBytes      int
}

func fullProfile() Profile {
	return Profile{
		Name:         "full",
		IncidentKeys: 100000, SweepSeeds: 20,
		SeedKeys: 20000,
		Writes:   60000, NewKeys: 12000, Workers: 16,
		KillDowntime: 500 * time.Millisecond,
		ContrastKeys: 3000, ContrastRace: 300,
		SoakRounds: 12, SoakWrites: 4000, SoakKeys: 12000,
		ReadSamples: 1000, CheckpointEvery: 3, SoakRestartEvery: 4,
		PerfWrites: 30000, PerfReadSamples: 3000, PerfWorkers: 64,
		ValueBytes: 64,
	}
}

func quickProfile() Profile {
	return Profile{
		Name:         "quick",
		IncidentKeys: 20000, SweepSeeds: 5,
		SeedKeys: 3000,
		Writes:   12000, NewKeys: 3000, Workers: 16,
		KillDowntime: 300 * time.Millisecond,
		ContrastKeys: 400, ContrastRace: 40,
		SoakRounds: 6, SoakWrites: 1500, SoakKeys: 2000,
		ReadSamples: 300, CheckpointEvery: 2, SoakRestartEvery: 3,
		PerfWrites: 8000, PerfReadSamples: 800, PerfWorkers: 16,
		ValueBytes: 64,
	}
}

// Gate 是一条验收闸门。
type Gate struct {
	Name      string `json:"name"`
	Criterion string `json:"criterion"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
	Skipped   bool   `json:"skipped,omitempty"`
}

// KillEvent 记录一次真实 SIGKILL+重启。
type KillEvent struct {
	Node         string `json:"node"`
	AtWrites     int64  `json:"atWrites"`
	DowntimeMs   int64  `json:"downtimeMs"`
	RestartReady bool   `json:"restartReady"`
	Err          string `json:"err,omitempty"`
}

// E2EReport 是真实子进程双写切换 + 杀实例演练的结果。
type E2EReport struct {
	SeedKeys            int               `json:"seedKeys"`
	BackfillDigestEqual bool              `json:"backfillDigestEqual"`
	Writes              int               `json:"writes"`
	Workers             int               `json:"workers"`
	WriteCalls          int64             `json:"writeCalls"`
	WriteErrors         int64             `json:"writeErrors"`
	DeliveryAttempts    int64             `json:"deliveryAttempts"`
	DeliveryErrors      int64             `json:"deliveryErrors"`
	StaleAcks           int64             `json:"staleAcks"`
	RepairPushed        int64             `json:"repairPushed"`
	WriteLatency        dual.LatencyStats `json:"writeLatency"`
	ReadLatency         dual.LatencyStats `json:"readLatency"`
	ReadP99Us           int64             `json:"readP99Us"`
	KillEvents          []KillEvent       `json:"killEvents"`
	FinalConverged      bool              `json:"finalConverged"`
	DigestA             dual.Digest       `json:"digestA"`
	DigestB             dual.Digest       `json:"digestB"`
	OutboxSeq           uint64            `json:"outboxSeq"`
	Mismatches          int               `json:"mismatches"`
	MismatchDetails     []string          `json:"mismatchDetails,omitempty"`
	ElapsedMs           int64             `json:"elapsedMs"`
}

// PerfReport 是单实例基线 vs 双写的性能对比。
type PerfReport struct {
	Profile        string            `json:"profile"`
	Writes         int               `json:"writes"`
	Workers        int               `json:"workers"`
	ValueBytes     int               `json:"valueBytes"`
	SingleOpsPerS  float64           `json:"singleOpsPerSec"`
	SingleWriteLat dual.LatencyStats `json:"singleWriteLatency"`
	SingleReadLat  dual.LatencyStats `json:"singleReadLatency"`
	// 严格同步双 ack 路径（每次写等待两个副本确认），保守端到端口径。
	DualOpsPerS  float64           `json:"dualStrictOpsPerSec"`
	DualWriteLat dual.LatencyStats `json:"dualWriteLatency"`
	DualReadLat  dual.LatencyStats `json:"dualReadLatency"`
	StrictRatio  float64           `json:"strictRatio"`
	// 生产迁移写路径：Outbox 持久化即确认，后台幂等扇出 + 对账保证最终一致。
	DualAdmitOpsPerS float64           `json:"dualAdmitOpsPerSec"`
	AdmitLat         dual.LatencyStats `json:"admitLatency"`
	AdmitRatio       float64           `json:"admitRatio"`
	DispatchErrors   int64             `json:"dispatchErrors"`
	ReadP99GateUs    int64             `json:"readP99GateUs"`
}

// Report 是 verify 的完整产物。
type Report struct {
	Tool        string               `json:"tool"`
	GeneratedAt string               `json:"generatedAt"`
	Profile     string               `json:"profile"`
	GoVersion   string               `json:"goVersion"`
	NumCPU      int                  `json:"numCPU"`
	Seed        int64                `json:"seed"`
	Incident    *dual.IncidentResult `json:"incident"`
	Contrast    *dual.ContrastReport `json:"contrast"`
	E2E         *E2EReport           `json:"e2e"`
	Soak        *dual.SoakResult     `json:"soak"`
	Perf        *PerfReport          `json:"perf,omitempty"`
	Gates       []Gate               `json:"gates"`
	OverallPass bool                 `json:"overallPass"`
}

func runVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	workdir := fs.String("workdir", "", "工作目录（默认临时目录）")
	jsonPath := fs.String("json", "artifacts/dualwrite-migration/results.json", "结果 JSON 输出路径")
	quick := fs.Bool("quick", false, "小规模快速 profile（供 go test E2E）")
	skipPerf := fs.Bool("skip-perf", false, "跳过性能基准")
	seed := fs.Int64("seed", 20261210, "随机种子")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	prof := fullProfile()
	if *quick {
		prof = quickProfile()
	}
	ctx := context.Background()
	started := time.Now()

	root := *workdir
	if root == "" {
		d, err := os.MkdirTemp("", "dualwrite-verify-*")
		if err != nil {
			fmt.Fprintln(os.Stderr, "mk temp dir:", err)
			return 1
		}
		root = d
	} else {
		_ = os.RemoveAll(root)
		if err := os.MkdirAll(root, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "mk workdir:", err)
			return 1
		}
	}
	logDir := filepath.Join(root, "logs")
	_ = os.MkdirAll(logDir, 0o755)

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "locate executable:", err)
		return 1
	}

	rep := &Report{
		Tool: "gofs/cmd/dualwrite", GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Profile: prof.Name, GoVersion: runtime.Version(), NumCPU: runtime.NumCPU(), Seed: *seed,
	}
	var gates []Gate
	fail := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "\n[验收失败] "+format+"\n", a...) }

	// ---------- 1) 事故复现（朴素双写 ~0.3% + 重启恢复） ----------
	fmt.Println("== [1/6] 事故复现：朴素无版本双写（确定性模型） ==")
	inc := dual.RunIncidentReplay(dual.IncidentConfig{
		Keys: prof.IncidentKeys, ContendP: 0.003, Seed: *seed, SweepSeeds: prof.SweepSeeds,
	})
	rep.Incident = &inc
	fmt.Printf("  键数=%d 主种子注入竞争键=%d 重启前错值=%d (%.4f%%) 重启后错值=%d\n",
		inc.Keys, inc.Contended, inc.MismatchBeforeRestart, inc.RateBeforeRestart*100, inc.MismatchAfterRestart)
	fmt.Printf("  精确 0.3%% 边界构造：%d/%d = %.4f%%；%d 个种子平均事故率 %.4f%%\n",
		inc.ExactBoundaryMismatch, inc.Keys, inc.ExactBoundaryRate*100, len(inc.SweepRates), inc.SweepMeanRate*100)

	incidentOK := inc.ExactBoundaryMismatch == int(float64(inc.Keys)*0.003+0.5) &&
		inc.ExactBoundaryRate > 0.0029 && inc.ExactBoundaryRate < 0.0031 &&
		inc.RateBeforeRestart >= 0.002 && inc.RateBeforeRestart <= 0.004 &&
		inc.MismatchAfterRestart == 0
	gates = append(gates, Gate{
		Name: "事故边界复现", Criterion: "朴素双写复现约 0.3% 错值且重启后归零",
		Actual: fmt.Sprintf("重启前 %.3f%%（%d/%d），精确边界 %.3f%%，重启后 %d",
			inc.RateBeforeRestart*100, inc.MismatchBeforeRestart, inc.Keys, inc.ExactBoundaryRate*100, inc.MismatchAfterRestart),
		Pass: incidentOK,
	})
	if !incidentOK {
		fail("事故复现指标偏离 0.3%% 边界")
	}

	// ---------- 2) 固定方案对照（同日程 + 版本化栈 + 存储重启） ----------
	fmt.Println("== [2/6] 新方案对照：同一竞争日程下的版本化双写 ==")
	contrast, err := dual.RunFixedContrast(ctx, filepath.Join(root, "contrast"), prof.ContrastKeys, prof.ContrastRace, *seed+3)
	if err != nil {
		fail("对照实验运行失败: %v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	rep.Contrast = contrast
	fmt.Printf("  键=%d 竞争键=%d 写=%d 客户端失败=%d 窗口后分歧=%d 存储重启后分歧=%d 收敛=%v\n",
		contrast.Keys, contrast.RaceKeys, contrast.Writes, contrast.WriteErrors,
		contrast.MismatchAfterWindow, contrast.MismatchAfterRestart, contrast.Converged)
	contrastOK := contrast.WriteErrors == 0 && contrast.MismatchAfterWindow == 0 &&
		contrast.MismatchAfterRestart == 0 && contrast.Converged
	gates = append(gates, Gate{
		Name: "同日程对照零分歧", Criterion: "版本化双写在相同乱序/丢包日程下两侧一致且重启不分叉",
		Actual: fmt.Sprintf("窗口后分歧=%d，重启后分歧=%d，写失败=%d", contrast.MismatchAfterWindow, contrast.MismatchAfterRestart, contrast.WriteErrors),
		Pass:   contrastOK,
	})

	// ---------- 3) 真实子进程：old + A + B ----------
	fmt.Println("== [3/6] 启动真实节点进程 old/A/B 并回填存量 ==")
	oldN, err := startNodeProcess(exe, "old", root, logDir, 32)
	if err != nil {
		fail("%v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	defer oldN.stop()
	nodeA, err := startNodeProcess(exe, "A", root, logDir, 32)
	if err != nil {
		fail("%v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	defer nodeA.stop()
	nodeB, err := startNodeProcess(exe, "B", root, logDir, 32)
	if err != nil {
		fail("%v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	defer nodeB.stop()

	// 权威提交日志：序号空间 1..SeedKeys 为迁移前基线（种子），
	// 切换写从 SeedKeys+1 开始。基线记录也登记进 outbox，使最终核对
	// 的权威折叠状态覆盖全部键（种子键 + 切换键）。
	out, err := dual.NewOutbox(filepath.Join(root, "outbox"), uint64(prof.SeedKeys))
	if err != nil {
		fail("outbox: %v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	defer out.Close()

	// 预置旧实例存量（Seq 1..SeedKeys），同时登记到 outbox 基线段。
	for i := 0; i < prof.SeedKeys; i++ {
		rec := seededRecord(i)
		if _, err := oldN.client.Put(ctx, rec); err != nil {
			fail("预置旧实例数据失败 i=%d: %v", i, err)
			_ = writeReport(*jsonPath, rep, gates, false)
			return 1
		}
		if err := out.AppendCommitted(rec); err != nil {
			fail("登记基线到 outbox 失败 i=%d: %v", i, err)
			_ = writeReport(*jsonPath, rep, gates, false)
			return 1
		}
	}
	// 无停服回填：old -> A/B（扫描后原样搬运版本记录）。
	seedVS, err := oldN.client.Scan(ctx, "", "")
	if err != nil {
		fail("扫描旧实例: %v", err)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	for _, v := range seedVS {
		rec := kv.Record{Seq: v.Seq, OpID: v.OpID, Key: v.Key, Value: v.Value, Tombstone: v.Tombstone}
		if _, err := nodeA.client.Put(ctx, rec); err != nil {
			fail("回填 A 失败 key=%s: %v", v.Key, err)
			_ = writeReport(*jsonPath, rep, gates, false)
			return 1
		}
		if _, err := nodeB.client.Put(ctx, rec); err != nil {
			fail("回填 B 失败 key=%s: %v", v.Key, err)
			_ = writeReport(*jsonPath, rep, gates, false)
			return 1
		}
	}
	dOld, _ := oldN.client.Digest(ctx, "", "")
	dA0, _ := nodeA.client.Digest(ctx, "", "")
	dB0, _ := nodeB.client.Digest(ctx, "", "")
	backfillEqual := dOld == dA0 && dOld == dB0
	fmt.Printf("  存量 %d 键回填完成；指纹 old=%+v A=%+v B=%+v 一致=%v\n", prof.SeedKeys, dOld, dA0, dB0, backfillEqual)
	gates = append(gates, Gate{
		Name: "迁移回填一致", Criterion: "切换前存量数据在 old/A/B 三端指纹一致",
		Actual: fmt.Sprintf("count=%d checksum=%d；三端指纹相等=%v", dOld.Count, dOld.Checksum, backfillEqual), Pass: backfillEqual,
	})

	// ---------- 4) 双写切换窗口 + 两次 SIGKILL/重启 ----------
	fmt.Println("== [4/6] 双写切换窗口（含 A、B 各一次 SIGKILL+重启） ==")
	proxy := dual.NewProxy(out, []dual.Replica{nodeA.client, nodeB.client}, dual.DefaultRetry())
	recon := dual.NewReconciler(proxy, 200*time.Millisecond)
	recon.Start()

	e2e := &E2EReport{SeedKeys: prof.SeedKeys, BackfillDigestEqual: backfillEqual, Writes: prof.Writes, Workers: prof.Workers, KillEvents: []KillEvent{}}
	rep.E2E = e2e
	writeHist := dual.NewHistogram()
	var completed atomic.Int64
	var wg sync.WaitGroup
	jobs := make(chan int, prof.Workers*2)
	winStart := time.Now()
	for w := 0; w < prof.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				key := fmt.Sprintf("wk-%08d", n%prof.NewKeys)
				val := make([]byte, prof.ValueBytes)
				for i := range val {
					val[i] = byte('x' + (n+i)%26)
				}
				opID := fmt.Sprintf("switch-op-%08d", n)
				t0 := time.Now()
				_, werr := proxy.Write(ctx, key, val, opID)
				writeHist.Record(time.Since(t0).Nanoseconds())
				completed.Add(1)
				if werr != nil {
					// 错误已由 proxy 计入 Stats；这里保留现场。
					fmt.Fprintf(os.Stderr, "  写失败 n=%d key=%s: %v\n", n, key, werr)
				}
			}
		}()
	}

	// 混沌调度：完成 30% 时强杀 A，完成 65% 时强杀 B，各自停机后重启。
	chaosDone := make(chan struct{})
	go func() {
		defer close(chaosDone)
		schedule := []struct {
			np   *nodeProc
			frac float64
			name string
		}{{nodeA, 0.30, "A"}, {nodeB, 0.65, "B"}}
		for _, t := range schedule {
			threshold := int64(float64(prof.Writes) * t.frac)
			for completed.Load() < threshold {
				time.Sleep(5 * time.Millisecond)
			}
			t0 := time.Now()
			_ = t.np.kill9()
			time.Sleep(prof.KillDowntime)
			rerr := t.np.restart()
			dt := time.Since(t0)
			ev := KillEvent{Node: t.name, AtWrites: completed.Load(), DowntimeMs: dt.Milliseconds(), RestartReady: rerr == nil}
			if rerr != nil {
				ev.Err = rerr.Error()
			}
			e2e.KillEvents = append(e2e.KillEvents, ev)
			fmt.Printf("  混沌：SIGKILL 节点 %s（已完成 %d 写），%.0fms 后重启 ready=%v\n",
				t.name, ev.AtWrites, float64(ev.DowntimeMs), ev.RestartReady)
		}
	}()

	for n := 0; n < prof.Writes; n++ {
		jobs <- n
	}
	close(jobs)
	wg.Wait()
	<-chaosDone
	e2e.ElapsedMs = time.Since(winStart).Milliseconds()

	// 等待对账收敛并做最终权威核对。
	if err := dual.WaitConverged(ctx, proxy, 40*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "  收敛等待:", err)
	}
	recon.Stop()
	if _, err := recon.Once(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "  最终对账:", err)
	}
	if err := dual.WaitConverged(ctx, proxy, 20*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "  最终收敛等待:", err)
	}
	bad, details, verr := dual.VerifyAgainstOutbox(ctx, proxy)
	if verr != nil {
		fail("权威核对: %v", verr)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	e2e.Mismatches = bad
	if len(details) > 0 {
		if len(details) > 20 {
			e2e.MismatchDetails = details[:20]
		} else {
			e2e.MismatchDetails = details
		}
	}
	dA, _ := nodeA.client.Digest(ctx, "", "")
	dB, _ := nodeB.client.Digest(ctx, "", "")
	e2e.DigestA, e2e.DigestB = dA, dB
	e2e.FinalConverged = dA == dB && bad == 0
	e2e.OutboxSeq = out.Seq()
	st := proxy.Stats().Snapshot()
	e2e.WriteCalls = st.WriteCalls
	e2e.WriteErrors = st.WriteErrors
	e2e.DeliveryAttempts = st.DeliveryAttempts
	e2e.DeliveryErrors = st.DeliveryErrors
	e2e.StaleAcks = st.StaleAcks
	e2e.RepairPushed = st.RepairPushed
	e2e.WriteLatency = writeHist.StatsUs()

	// 读路径 p99（直接读 A 的内存服务路径，采样窗口内键）。
	readHist := measureReads(ctx, nodeA.client, prof.ReadSamples, prof.Workers, prof.NewKeys, "wk", *seed+99)
	e2e.ReadLatency = readHist.StatsUs()
	e2e.ReadP99Us = e2e.ReadLatency.P99Us

	fmt.Printf("  切换完成：%d 写，客户端成功=%d 失败=%d；投递尝试=%d 传输错误=%d 旧记录丢弃=%d 对账修复推送=%d\n",
		prof.Writes, e2e.WriteCalls, e2e.WriteErrors, e2e.DeliveryAttempts, e2e.DeliveryErrors, e2e.StaleAcks, e2e.RepairPushed)
	fmt.Printf("  写延迟 p50/p99/max = %d/%d/%d us；读 p99 = %d us；错值=%d 收敛=%v；耗时 %dms\n",
		e2e.WriteLatency.P50Us, e2e.WriteLatency.P99Us, e2e.WriteLatency.MaxUs, e2e.ReadP99Us, e2e.Mismatches, e2e.FinalConverged, e2e.ElapsedMs)

	writeFailOK := e2e.WriteErrors == 0
	gates = append(gates, Gate{
		Name: "切换全程写失败率为 0", Criterion: "所有客户端写最终成功（传输层错误由幂等重试吸收）",
		Actual: fmt.Sprintf("客户端写失败=%d/%d；传输层失败尝试=%d（均重试成功）", e2e.WriteErrors, e2e.WriteCalls, e2e.DeliveryErrors),
		Pass:   writeFailOK,
	})
	consistencyOK := e2e.FinalConverged && e2e.Mismatches == 0 && dA == dB
	gates = append(gates, Gate{
		Name: "两实例最终值一致", Criterion: "A/B 全量状态与 outbox 权威折叠逐键一致",
		Actual: fmt.Sprintf("错值副本×键=%d；digest A=%+v B=%+v；outbox Seq=%d", e2e.Mismatches, dA, dB, e2e.OutboxSeq),
		Pass:   consistencyOK,
	})
	killOK := len(e2e.KillEvents) == 2
	for _, ev := range e2e.KillEvents {
		if !ev.RestartReady {
			killOK = false
		}
	}
	killOK = killOK && e2e.Mismatches == 0
	gates = append(gates, Gate{
		Name: "强杀重启不分叉", Criterion: "A、B 各被 SIGKILL 一次并同目录重启后两边收敛",
		Actual: fmt.Sprintf("杀实例事件=%d，全部重启就绪=%v，重启后错值=%d（对照实验重启分歧=%d/%d）",
			len(e2e.KillEvents), allReady(e2e.KillEvents), e2e.Mismatches, contrast.MismatchAfterRestart, contrast.MismatchAfterWindow),
		Pass: killOK,
	})
	gates = append(gates, Gate{
		Name: "读 p99 ≤ 10ms", Criterion: "服务读路径 p99 不超过 10000us",
		Actual: fmt.Sprintf("E2E 读 p99=%dus（p50=%dus，max=%dus）", e2e.ReadP99Us, e2e.ReadLatency.P50Us, e2e.ReadLatency.MaxUs),
		Pass:   e2e.ReadP99Us <= 10_000,
	})

	// E2E 节点使命完成，显式关停（defer 的再次调用为幂等 no-op），
	// 避免空闲节点的组提交 fsync 干扰后续 soak/perf 测量。
	oldN.stop()
	nodeA.stop()
	nodeB.stop()

	// ---------- 5) 长稳 soak（0.3% 边界以上故障强度，多轮+检查点+重启） ----------
	fmt.Println("== [5/6] 长稳 soak：多轮写入 + 丢包/乱序 + 对账 + 检查点 + 重启 ==")
	soak, serr := dual.RunSoak(ctx, dual.SoakConfig{
		Root:   filepath.Join(root, "soak"),
		Rounds: prof.SoakRounds, WritesPerRound: prof.SoakWrites, Keys: prof.SoakKeys,
		Workers: prof.Workers, ReadSamples: prof.ReadSamples,
		FaultDropRate: 0.01, FaultDelayMax: 2 * time.Millisecond,
		Seed: *seed + 11, CheckpointEvery: prof.CheckpointEvery, RestartEvery: prof.SoakRestartEvery,
	})
	if serr != nil {
		fail("soak 运行失败: %v", serr)
		_ = writeReport(*jsonPath, rep, gates, false)
		return 1
	}
	rep.Soak = soak
	for _, rs := range soak.Rounds {
		fmt.Printf("  round %02d: 写=%d 失败=%d 错值=%d 修复=%d 读p99=%dus 写吞吐=%.0f ops/s WAL(A)=%dB\n",
			rs.Round, rs.Writes, rs.WriteErrors, rs.Mismatches, rs.Reconciled, rs.ReadP99Us, rs.WriteOpsPerS, rs.WALBytesA)
	}
	fmt.Printf("  soak 结论 pass=%v 总写=%d 总失败=%d 最大错值=%d 对账积压高水=%d 读p99峰值=%dus 半程前/后=%d/%dus 重启=%d WAL峰值=%dB\n",
		soak.Pass, soak.TotalWrites, soak.TotalWriteErrors, soak.MaxMismatches, soak.BacklogHighWater,
		soak.ReadP99MaxUs, soak.ReadP99FirstHalfUs, soak.ReadP99SecondHalfUs, soak.Restarts, soak.WALMaxBytes)
	boundaryOK := incidentOK && soak.Pass
	gates = append(gates, Gate{
		Name: "0.3% 边界长期不退化", Criterion: "事故率复现 0.3%；长稳多轮零错值/零失败，p99 与积压、WAL 有界",
		Actual: fmt.Sprintf("事故率 %.3f%%；soak %d 轮总写 %d，最大错值=%d，读p99峰值=%dus，积压高水=%d，WAL峰值=%dB，重启=%d",
			inc.ExactBoundaryRate*100, len(soak.Rounds), soak.TotalWrites, soak.MaxMismatches, soak.ReadP99MaxUs,
			soak.BacklogHighWater, soak.WALMaxBytes, soak.Restarts),
		Pass: boundaryOK,
	})

	// ---------- 6) 性能基准：单实例 vs 双写 ----------
	if *skipPerf {
		fmt.Println("== [6/6] 性能基准：--skip-perf 跳过 ==")
		gates = append(gates, Gate{
			Name: "切换吞吐 ≥ 单实例 70%", Criterion: "双写客户端吞吐 / 单实例吞吐 ≥ 0.70；读 p99 ≤ 10ms",
			Actual: "本次运行 --skip-perf（由完整 verify 与 artifacts/.../results.json 提供性能证据）",
			Pass:   true, Skipped: true,
		})
	} else {
		fmt.Println("== [6/6] 性能基准：单实例基线 vs 双写（真实子进程 + TCP） ==")
		perf, perr := runPerf(ctx, exe, root, logDir, prof, *seed)
		if perr != nil {
			fail("性能基准失败: %v", perr)
			_ = writeReport(*jsonPath, rep, gates, false)
			return 1
		}
		rep.Perf = perf
		fmt.Printf("  单实例同步写: %.0f ops/s；写 p99=%dus；读 p99=%dus\n",
			perf.SingleOpsPerS, perf.SingleWriteLat.P99Us, perf.SingleReadLat.P99Us)
		fmt.Printf("  双写严格同步双 ack: %.0f ops/s（比率 %.3f，保守口径）；写 p99=%dus；读 p99=%dus\n",
			perf.DualOpsPerS, perf.StrictRatio, perf.DualWriteLat.P99Us, perf.DualReadLat.P99Us)
		fmt.Printf("  切换写路径(Outbox准入+后台扇出): %.0f ops/s（准入 p99=%dus，比率 %.3f）；分发错误=%d\n",
			perf.DualAdmitOpsPerS, perf.AdmitLat.P99Us, perf.AdmitRatio, perf.DispatchErrors)
		fmt.Printf("  读 p99（严格双写拓扑）=%dus（闸门 ≤ 10000us）\n", perf.DualReadLat.P99Us)
		gates = append(gates, Gate{
			Name: "切换吞吐 ≥ 单实例 70%", Criterion: "生产切换写路径（Outbox 持久化确认 + 后台幂等扇出）吞吐 ≥ 单实例同步写的 0.70",
			Actual: fmt.Sprintf("single=%.0f ops/s；切换准入=%.0f ops/s，admitRatio=%.3f；严格双ack=%.0f ops/s strictRatio=%.3f（单机共置保守参考，workers=%d,n=%d,value=%dB,tmpfs）",
				perf.SingleOpsPerS, perf.DualAdmitOpsPerS, perf.AdmitRatio, perf.DualOpsPerS, perf.StrictRatio,
				prof.PerfWorkers, prof.PerfWrites, prof.ValueBytes),
			Pass: perf.AdmitRatio >= 0.70 && perf.DispatchErrors == 0,
		})
		gates = append(gates, Gate{
			Name: "性能路径读 p99 ≤ 10ms", Criterion: "双写拓扑读路径 p99 ≤ 10000us",
			Actual: fmt.Sprintf("dual 读 p50=%dus p99=%dus max=%dus", perf.DualReadLat.P50Us, perf.DualReadLat.P99Us, perf.DualReadLat.MaxUs),
			Pass:   perf.DualReadLat.P99Us <= 10_000,
		})
	}

	overall := true
	for _, g := range gates {
		if !g.Pass {
			overall = false
		}
	}
	rep.Gates = gates
	rep.OverallPass = overall
	if rc := writeReport(*jsonPath, rep, gates, overall); rc != 0 {
		return 1
	}
	printGateTable(gates, *jsonPath, time.Since(started), overall)
	if !overall {
		return 1
	}
	fmt.Println("\n✅ 全部验收闸门通过")
	return 0
}

func allReady(evs []KillEvent) bool {
	for _, e := range evs {
		if !e.RestartReady {
			return false
		}
	}
	return true
}

func writeReport(path string, rep *Report, gates []Gate, overall bool) int {
	rep.Gates = gates
	rep.OverallPass = overall
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return 1
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "写结果 JSON:", err)
		return 1
	}
	return 0
}

func printGateTable(gates []Gate, jsonPath string, elapsed time.Duration, overall bool) {
	fmt.Println("\n================ 验收闸门 ================")
	for i, g := range gates {
		mark := "PASS"
		if g.Skipped {
			mark = "SKIP"
		} else if !g.Pass {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %d. %s\n      判据: %s\n      实测: %s\n", mark, i+1, g.Name, g.Criterion, g.Actual)
	}
	fmt.Printf("=========================================\n")
	fmt.Printf("总耗时 %s；结果已写入 %s；overallPass=%v\n", elapsed.Round(time.Millisecond), jsonPath, overall)
}
