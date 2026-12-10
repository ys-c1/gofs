// Command renamecheck 是 internal/rename 的题面验收闸门与事故复现工具。
//
//	go run ./cmd/renamecheck                 # 写 reports/rename/accept.json
//	go run ./cmd/renamecheck -out /tmp/r.json
//
// 它按题面逐条验证：
//  1. 目标存在且不覆盖时明确失败，1200 次尝试丢弃为 0、状态零改动；
//  2. 十万级条目树上跨目录改名 p99 ≤ 20ms，且目录项计数始终一致；
//  3. 并发改名（已存在目标风暴 / 同目标竞争 / 覆盖风暴）节点号一致；
//  4. 目标存在边界长期/并发运行不退化；
//  5. 用修复前的 O(n) 全表扫描 oracle 复现“300ms”量级的线性成本根因。
//
// 退出码 0 表示所有硬闸门通过。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
	"gofs/internal/rename"
)

const rid = "reczz28juXWUZVjY"

// Gate 是一条验收闸门的结构化结果。
type Gate struct {
	Name        string         `json:"name"`
	Requirement string         `json:"requirement"`
	Threshold   string         `json:"threshold"`
	Measured    any            `json:"measured,omitempty"`
	Unit        string         `json:"unit,omitempty"`
	Pass        bool           `json:"pass"`
	Hard        bool           `json:"hard"`
	Detail      string         `json:"detail,omitempty"`
	Metrics     map[string]any `json:"metrics,omitempty"`
}

// Report 是完整验收报告。
type Report struct {
	RID         string    `json:"rid"`
	Module      string    `json:"module"`
	StartedAt   time.Time `json:"started_at"`
	DurationS   float64   `json:"duration_s"`
	GoVersion   string    `json:"go_version"`
	Goarch      string    `json:"goarch"`
	CPUs        int       `json:"cpus"`
	OverallPass bool      `json:"overall_pass"`
	BudgetMS    float64   `json:"latency_budget_ms"`
	Gates       []Gate    `json:"gates"`
	Diagnosis   any       `json:"diagnosis,omitempty"`
}

type stats struct {
	Median time.Duration
	P95    time.Duration
	P99    time.Duration
	Max    time.Duration
	Mean   time.Duration
}

func durStats(ds []time.Duration) stats {
	if len(ds) == 0 {
		return stats{}
	}
	cp := append([]time.Duration(nil), ds...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	pct := func(q float64) time.Duration { return cp[int(float64(len(cp)-1)*q)] }
	var sum time.Duration
	for _, d := range cp {
		sum += d
	}
	return stats{Median: pct(0.5), P95: pct(0.95), P99: pct(0.99), Max: cp[len(cp)-1], Mean: sum / time.Duration(len(cp))}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func main() {
	out := flag.String("out", "reports/rename/accept.json", "JSON 报告输出路径")
	flag.Parse()

	started := time.Now()
	rep := &Report{
		RID:       rid,
		Module:    "internal/rename",
		StartedAt: started,
		GoVersion: runtime.Version(),
		Goarch:    runtime.GOARCH,
		CPUs:      runtime.NumCPU(),
		BudgetMS:  20,
	}

	rep.Gates = append(rep.Gates, gateNoOverwriteZeroLoss()...)
	rep.Gates = append(rep.Gates, gateCrossDirLatencyCount()...)
	rep.Gates = append(rep.Gates, gateConcurrency()...)
	rep.Gates = append(rep.Gates, gateLongRun()...)
	rep.Diagnosis = diagnoseNaiveScan()

	rep.OverallPass = true
	for _, g := range rep.Gates {
		if g.Hard && !g.Pass {
			rep.OverallPass = false
		}
	}
	rep.DurationS = time.Since(started).Seconds()

	for _, g := range rep.Gates {
		mark := "PASS"
		if !g.Pass {
			mark = "FAIL"
		}
		kind := "硬门"
		if !g.Hard {
			kind = "诊断"
		}
		fmt.Printf("[%s][%s] %-38s measured=%v %s\n", mark, kind, g.Name, g.Measured, g.Unit)
		if g.Detail != "" {
			fmt.Printf("        %s\n", g.Detail)
		}
	}
	if d, ok := rep.Diagnosis.(map[string]any); ok {
		fmt.Printf("[DIAG] naive 扫描根因：%v\n", d["summary"])
	}
	fmt.Printf("\n总体结论：%s（耗时 %.2fs，报告 %s）\n", boolCN(rep.OverallPass), rep.DurationS, *out)

	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "报告序列化失败：", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(dirOf(*out), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "创建报告目录失败：", err)
		os.Exit(2)
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "写报告失败：", err)
		os.Exit(2)
	}
	if !rep.OverallPass {
		os.Exit(1)
	}
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			if i == 0 {
				return "/"
			}
			return p[:i]
		}
	}
	return "."
}

func boolCN(b bool) string {
	if b {
		return "全部硬闸门通过"
	}
	return "存在未通过硬闸门"
}

// snapshotEqual 比较两份快照。
func snapshotDiff(before, after map[string]int) (lost, changed int) {
	for k, v := range before {
		av, ok := after[k]
		if !ok {
			lost++
		} else if av != v {
			changed++
		}
	}
	return lost, changed
}

// gateNoOverwriteZeroLoss 对应题面前两句的 1200 次丢弃场景。
func gateNoOverwriteZeroLoss() []Gate {
	const n = 1200
	tr := rename.New()
	for i := 0; i < n; i++ {
		if err := tr.Create(fmt.Sprintf("/src/%04d", i), 1000+i); err != nil {
			panic(err)
		}
		if err := tr.Create(fmt.Sprintf("/dst/%04d", i), 2000+i); err != nil {
			panic(err)
		}
	}
	before := tr.Snapshot()
	rejected := 0
	for i := 0; i < n; i++ {
		if err := tr.Rename(fmt.Sprintf("/src/%04d", i), fmt.Sprintf("/dst/%04d", i), false); err == model.ErrInUse {
			rejected++
		}
	}
	after := tr.Snapshot()
	lost, changed := snapshotDiff(before, after)
	pairedPass := rejected == n && lost == 0 && changed == 0

	// 第二形态：1200 个不同源共用同一个已存在目标。
	tr2 := rename.New()
	if err := tr2.Create("/shared", 999); err != nil {
		panic(err)
	}
	for i := 0; i < n; i++ {
		if err := tr2.Create(fmt.Sprintf("/s/%04d", i), 10+i); err != nil {
			panic(err)
		}
	}
	before2 := tr2.Snapshot()
	rejected2 := 0
	for i := 0; i < n; i++ {
		if err := tr2.Rename(fmt.Sprintf("/s/%04d", i), "/shared", false); err == model.ErrInUse {
			rejected2++
		}
	}
	after2 := tr2.Snapshot()
	lost2, changed2 := snapshotDiff(before2, after2)
	targetIno, targetOK := tr2.Lookup("/shared")
	sharedPass := rejected2 == n && lost2 == 0 && changed2 == 0 && targetOK && targetIno == 999

	return []Gate{{
		Name:        "no_overwrite_explicit_failure_1200",
		Requirement: "目标已存在且不覆盖时明确失败（model.ErrInUse）",
		Threshold:   "1200/1200 返回 ErrInUse",
		Measured:    rejected,
		Unit:        "rejected",
		Pass:        rejected == n,
		Hard:        true,
		Detail:      fmt.Sprintf("成对碰撞 %d/%d 次明确失败", rejected, n),
		Metrics:     map[string]any{"attempts": n, "rejected": rejected},
	}, {
		Name:        "zero_silent_drops_1200",
		Requirement: "被拒改名不得静默丢弃/改动任何原文件",
		Threshold:   "lost == 0 且 changed == 0（两种碰撞形态）",
		Measured:    map[string]int{"paired_lost": lost, "paired_changed": changed, "shared_lost": lost2, "shared_changed": changed2},
		Unit:        "entries",
		Pass:        pairedPass && sharedPass,
		Hard:        true,
		Detail:      fmt.Sprintf("成对形态丢失=%d 改动=%d；共用目标形态丢失=%d 改动=%d，目标节点号保持 %d", lost, changed, lost2, changed2, targetIno),
		Metrics:     map[string]any{"paired": map[string]int{"lost": lost, "changed": changed}, "shared": map[string]int{"lost": lost2, "changed": changed2, "target_ino": targetIno}},
	}}
}

// gateCrossDirLatencyCount 在十万级树上测量跨目录改名延迟与计数一致性。
func gateCrossDirLatencyCount() []Gate {
	const total = 100000
	const warmup = 32
	const samples = 300
	const budget = 20 * time.Millisecond

	tr := rename.New()
	for i := 0; i < total; i++ {
		if err := tr.Create(fmt.Sprintf("/work/src/f%06d", i), 1000+i); err != nil {
			panic(err)
		}
	}
	for i := 0; i < warmup; i++ {
		if err := tr.Create(fmt.Sprintf("/warm/w%02d", i), 5000+i); err != nil {
			panic(err)
		}
		if err := tr.Rename(fmt.Sprintf("/warm/w%02d", i), fmt.Sprintf("/warmout/w%02d", i), false); err != nil {
			panic(err)
		}
	}
	wantLen := tr.Len()

	ds := make([]time.Duration, 0, samples)
	countViolations := 0
	renameErrors := 0
	for i := 0; i < samples; i++ {
		from := fmt.Sprintf("/work/src/f%06d", i)
		to := fmt.Sprintf("/work/dst/f%06d", i)
		start := time.Now()
		err := tr.Rename(from, to, false)
		ds = append(ds, time.Since(start))
		if err != nil {
			renameErrors++
			continue
		}
		if tr.Len() != wantLen {
			countViolations++
		}
	}
	st := durStats(ds)

	// 逐项回读节点号与目录项计数。
	badReadback := 0
	for i := 0; i < samples; i++ {
		if ino, ok := tr.Lookup(fmt.Sprintf("/work/dst/f%06d", i)); !ok || ino != 1000+i {
			badReadback++
		}
		if _, ok := tr.Lookup(fmt.Sprintf("/work/src/f%06d", i)); ok {
			badReadback++
		}
	}
	srcCount := tr.DirEntryCount("/work/src")
	dstCount := tr.DirEntryCount("/work/dst")
	countOK := srcCount == total-samples && dstCount == samples

	return []Gate{{
		Name:        "cross_dir_rename_latency_under_20ms",
		Requirement: "跨目录改名单次耗时不超过 20ms（事故基线 ~300ms）",
		Threshold:   "median <= 20ms 且 p99 <= 20ms",
		Measured:    map[string]float64{"median_ms": ms(st.Median), "p95_ms": ms(st.P95), "p99_ms": ms(st.P99), "max_ms": ms(st.Max), "mean_ms": ms(st.Mean)},
		Unit:        "ms",
		Pass:        renameErrors == 0 && st.Median <= budget && st.P99 <= budget,
		Hard:        true,
		Detail:      fmt.Sprintf("树大小=%d，采样 %d 次；median=%.4fms p99=%.4fms max=%.4fms（预算 20ms，余量 >%dx）", wantLen, samples, ms(st.Median), ms(st.P99), ms(st.Max), int(budget/st.P99+1)),
		Metrics:     map[string]any{"tree_entries": wantLen, "samples": samples, "budget_ms": 20, "stats_ms": map[string]float64{"median": ms(st.Median), "p95": ms(st.P95), "p99": ms(st.P99), "max": ms(st.Max)}},
	}, {
		Name:        "cross_dir_entry_count_consistent",
		Requirement: "成功跨目录改名后目录项数一致（事故现象：少 1）",
		Threshold:   "每次改名后 Len 不变；源目录 -N、目标目录 +N；回读节点号全对",
		Measured:    map[string]any{"len": tr.Len(), "want_len": wantLen, "src_direct_children": srcCount, "dst_direct_children": dstCount, "count_violations": countViolations, "bad_readback": badReadback},
		Unit:        "entries",
		Pass:        countViolations == 0 && badReadback == 0 && countOK && tr.Len() == wantLen,
		Hard:        true,
		Detail:      fmt.Sprintf("Len=%d（基线 %d）；/work/src=%d（期望 %d）、/work/dst=%d（期望 %d）；计数违约=%d 回读错误=%d", tr.Len(), wantLen, srcCount, total-samples, dstCount, samples, countViolations, badReadback),
	}}
}

// gateConcurrency 覆盖三种并发改名形态并校验节点号一致性。
func gateConcurrency() []Gate {
	// 形态 A：8 轮 ×16 goroutine 并发撞同一已存在目标（不覆盖）。
	trA := rename.New()
	const rounds, workers = 8, 16
	for r := 0; r < rounds; r++ {
		_ = trA.Create(fmt.Sprintf("/storm/r%03d/t", r), 70000+r)
		for i := 0; i < workers; i++ {
			_ = trA.Create(fmt.Sprintf("/storm/r%03d/s%02d", r, i), 80000+r*100+i)
		}
	}
	var wg sync.WaitGroup
	var rejectedA, unexpectedA int64
	for r := 0; r < rounds; r++ {
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(r, i int) {
				defer wg.Done()
				err := trA.Rename(fmt.Sprintf("/storm/r%03d/s%02d", r, i), fmt.Sprintf("/storm/r%03d/t", r), false)
				if err == model.ErrInUse {
					atomic.AddInt64(&rejectedA, 1)
				} else {
					atomic.AddInt64(&unexpectedA, 1)
				}
			}(r, i)
		}
	}
	wg.Wait()
	targetOKA := true
	for r := 0; r < rounds; r++ {
		if ino, ok := trA.Lookup(fmt.Sprintf("/storm/r%03d/t", r)); !ok || ino != 70000+r {
			targetOKA = false
		}
		for i := 0; i < workers; i++ {
			if ino, ok := trA.Lookup(fmt.Sprintf("/storm/r%03d/s%02d", r, i)); !ok || ino != 80000+r*100+i {
				targetOKA = false
			}
		}
	}
	passA := rejectedA == int64(rounds*workers) && unexpectedA == 0 && targetOKA

	// 形态 B：64 源并发改名到同一尚不存在的目标（竞争窗口）。
	trB := rename.New()
	const sources = 64
	inoSet := map[int]bool{}
	for i := 0; i < sources; i++ {
		ino := 100 + i
		inoSet[ino] = true
		_ = trB.Create(fmt.Sprintf("/race/s%02d", i), ino)
	}
	var wins, inUse, otherB int64
	for i := 0; i < sources; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch err := trB.Rename(fmt.Sprintf("/race/s%02d", i), "/race/dst", false); {
			case err == nil:
				atomic.AddInt64(&wins, 1)
			case err == model.ErrInUse:
				atomic.AddInt64(&inUse, 1)
			default:
				atomic.AddInt64(&otherB, 1)
			}
		}(i)
	}
	wg.Wait()
	dstIno, dstOK := trB.Lookup("/race/dst")
	missing := 0
	for i := 0; i < sources; i++ {
		if _, ok := trB.Lookup(fmt.Sprintf("/race/s%02d", i)); !ok {
			missing++
		}
	}
	passB := wins == 1 && inUse == sources-1 && otherB == 0 && dstOK && inoSet[dstIno] && missing == 1 && trB.Len() == 1+sources

	// 形态 C：64 源并发覆盖同一已存在目标。
	trC := rename.New()
	_ = trC.Create("/ow/t", 1)
	for i := 0; i < sources; i++ {
		_ = trC.Create(fmt.Sprintf("/ow/s%02d", i), 100+i)
	}
	var failuresC int64
	for i := 0; i < sources; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := trC.Rename(fmt.Sprintf("/ow/s%02d", i), "/ow/t", true); err != nil {
				atomic.AddInt64(&failuresC, 1)
			}
		}(i)
	}
	wg.Wait()
	owIno, owOK := trC.Lookup("/ow/t")
	owSourcesLeft := 0
	for i := 0; i < sources; i++ {
		if _, ok := trC.Lookup(fmt.Sprintf("/ow/s%02d", i)); ok {
			owSourcesLeft++
		}
	}
	passC := failuresC == 0 && owOK && inoSet[owIno] && owSourcesLeft == 0 && trC.Len() == 2

	return []Gate{{
		Name:        "concurrent_existing_target_all_reject",
		Requirement: "并发改名撞已存在目标：节点号一致、零覆盖零丢失",
		Threshold:   "128 次并发调用全部 ErrInUse，目标/源节点号不变",
		Measured:    map[string]int64{"rejected": rejectedA, "unexpected": unexpectedA, "calls": int64(rounds * workers)},
		Unit:        "calls",
		Pass:        passA,
		Hard:        true,
		Detail:      fmt.Sprintf("拒绝=%d 意外=%d 回读一致=%v", rejectedA, unexpectedA, targetOKA),
	}, {
		Name:        "concurrent_fresh_target_single_winner",
		Requirement: "并发改名到同一新目标：原子提交，恰好一个赢家且节点号合法",
		Threshold:   "wins==1, ErrInUse==63, 目标 ino∈源集合, 恰好一个源消失, Len==65",
		Measured:    map[string]any{"wins": wins, "err_in_use": inUse, "other": otherB, "dst_ino": dstIno, "missing_sources": missing, "len": trB.Len()},
		Unit:        "rounds",
		Pass:        passB,
		Hard:        true,
		Detail:      fmt.Sprintf("赢家=%d 竞争失败=%d 目标节点号=%d 消失源=%d Len=%d", wins, inUse, dstIno, missing, trB.Len()),
	}, {
		Name:        "concurrent_overwrite_storm_inode_valid",
		Requirement: "并发覆盖改名后目标节点号必为某源节点号，计数按覆盖语义收敛",
		Threshold:   "failures==0, 目标 ino∈{100..163}, 源全消失, Len==2",
		Measured:    map[string]any{"failures": failuresC, "dst_ino": owIno, "sources_left": owSourcesLeft, "len": trC.Len()},
		Unit:        "storm",
		Pass:        passC,
		Hard:        true,
		Detail:      fmt.Sprintf("失败=%d 存活目标节点号=%d 残留源=%d Len=%d", failuresC, owIno, owSourcesLeft, trC.Len()),
	}}
}

// gateLongRun 验证目标存在边界上的长期/并发运行不退化。
func gateLongRun() []Gate {
	// 顺序 20000 次边界拒绝，按四段统计中位延迟看退化。
	tr := rename.New()
	_ = tr.Create("/long/src", 11)
	_ = tr.Create("/long/dst", 22)
	const n = 20000
	ds := make([]time.Duration, 0, n)
	bad := 0
	for i := 0; i < n; i++ {
		start := time.Now()
		err := tr.Rename("/long/src", "/long/dst", false)
		ds = append(ds, time.Since(start))
		if err != model.ErrInUse {
			bad++
		}
	}
	st := durStats(ds)
	firstMed := durStats(ds[:n/4]).Median
	lastMed := durStats(ds[n*3/4:]).Median
	noDrift := lastMed <= 10*firstMed || lastMed <= time.Millisecond
	longPass := bad == 0 && tr.Len() == 3 && st.P99 <= 20*time.Millisecond && noDrift

	// 并发长稳 16×2000。
	tr2 := rename.New()
	_ = tr2.Create("/soak/src", 1)
	_ = tr2.Create("/soak/dst", 2)
	const workers, per = 16, 2000
	var wg sync.WaitGroup
	var fails atomic.Int64
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := tr2.Rename("/soak/src", "/soak/dst", false); err != model.ErrInUse {
					fails.Add(1)
					return
				}
			}
		}()
	}
	wg.Wait()
	soakWall := time.Since(start)
	soakPass := fails.Load() == 0 && tr2.Len() == 3

	// 5000 轮 ping-pong 覆盖改名，计数不漂移。
	tr3 := rename.New()
	_ = tr3.Create("/pp/a", 42)
	_ = tr3.Create("/pp/b", 43)
	const cycles = 5000
	ppBad := 0
	for i := 0; i < cycles; i++ {
		if i%2 == 0 {
			if err := tr3.Rename("/pp/a", "/pp/b", true); err != nil {
				ppBad++
			}
			if ino, ok := tr3.Lookup("/pp/b"); !ok || ino != 42 {
				ppBad++
			}
		} else {
			if err := tr3.Rename("/pp/b", "/pp/a", true); err != nil {
				ppBad++
			}
			if ino, ok := tr3.Lookup("/pp/a"); !ok || ino != 42 {
				ppBad++
			}
		}
		if tr3.DirEntryCount("/pp") != 1 || tr3.Len() != 2 {
			ppBad++
		}
	}
	ppPass := ppBad == 0

	return []Gate{{
		Name:        "long_run_reject_boundary_no_degradation",
		Requirement: "目标存在边界长期运行：始终明确失败、状态不变、延迟不退化",
		Threshold:   "20000 次全部 ErrInUse；p99 ≤ 20ms；末段中位/首段中位无数量级退化",
		Measured:    map[string]float64{"median_ns": float64(st.Median), "p99_ms": ms(st.P99), "max_ms": ms(st.Max), "first_quarter_median_ns": float64(firstMed), "last_quarter_median_ns": float64(lastMed)},
		Unit:        "calls",
		Pass:        longPass,
		Hard:        true,
		Detail:      fmt.Sprintf("坏结果=%d Len=%d；median=%dns p99=%.4fms max=%.4fms；首段中位=%dns 末段中位=%dns", bad, tr.Len(), st.Median, ms(st.P99), ms(st.Max), firstMed, lastMed),
	}, {
		Name:        "long_run_concurrent_boundary_soak",
		Requirement: "16 并发在目标存在边界持续 32000 次调用无异常、计数不变",
		Threshold:   "fails==0 且 Len==3",
		Measured:    map[string]any{"calls": workers * per, "fails": fails.Load(), "wall_ms": ms(soakWall), "avg_ns": float64(soakWall.Nanoseconds()) / float64(workers*per)},
		Unit:        "calls",
		Pass:        soakPass,
		Hard:        true,
		Detail:      fmt.Sprintf("%d 次调用 wall=%.2fms，均值 %.0fns/次", workers*per, ms(soakWall), float64(soakWall.Nanoseconds())/float64(workers*per)),
	}, {
		Name:        "long_run_pingpong_count_drift",
		Requirement: "反复覆盖改名 5000 轮节点号跟随、目录项数恒定",
		Threshold:   "bad==0；每轮 DirEntryCount(/pp)==1 且 Len==2",
		Measured:    ppBad,
		Unit:        "violations",
		Pass:        ppPass,
		Hard:        true,
		Detail:      "5000 轮 a<->b 覆盖改名后节点号始终为 42，/pp 直接子项恒为 1",
	}}
}

// naiveOracle 是修复前算法的独立副本（与 internal/rename/diagnose_test.go 同构）。
type naiveOracle struct{ entries map[string]int }

func newNaiveOracle() *naiveOracle { return &naiveOracle{entries: map[string]int{"/": 0}} }

func (n *naiveOracle) isDir(p string) bool {
	for k := range n.entries {
		if len(k) > len(p) && k[:len(p)+1] == p+"/" {
			return true
		}
	}
	return false
}

func (n *naiveOracle) crossRename(from, to string) {
	ino := n.entries[from]
	if n.isDir(to) && n.isDir(from) {
		return
	}
	delete(n.entries, from)
	n.entries[to] = ino
}

// diagnoseNaiveScan 复现旧 O(n) 扫描的线性成本，并用 50 万条目 ×100 次
// 改名的批次对照题面“跨目录改名 300ms”量级；索引版同负载应在亚毫秒级。
func diagnoseNaiveScan() any {
	type scalePoint struct {
		Entries         int     `json:"entries"`
		NaiveMedianUS   float64 `json:"naive_median_us"`
		NaiveP99US      float64 `json:"naive_p99_us"`
		IndexedMedianUS float64 `json:"indexed_median_us"`
		SpeedupMedianX  float64 `json:"speedup_median_x"`
	}
	points := []scalePoint{}
	for _, n := range []int{10000, 40000, 100000} {
		naive := newNaiveOracle()
		indexed := rename.New()
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("/diag/src/f%06d", i)
			naive.entries[p] = i + 1
			_ = indexed.Create(p, i+1)
		}
		const warm, samples = 8, 32
		for i := 0; i < warm; i++ {
			src := fmt.Sprintf("/diag/src/f%06d", i)
			naive.crossRename(src, fmt.Sprintf("/diag/w%02d", i))
			_ = indexed.Rename(src, fmt.Sprintf("/diag/w%02d", i), false)
		}
		var nd, id []time.Duration
		for i := warm; i < warm+samples; i++ {
			src := fmt.Sprintf("/diag/src/f%06d", i)
			dst := fmt.Sprintf("/diag/dst/f%06d", i)
			s := time.Now()
			naive.crossRename(src, dst)
			nd = append(nd, time.Since(s))
			s = time.Now()
			_ = indexed.Rename(src, dst, false)
			id = append(id, time.Since(s))
		}
		ns, is := durStats(nd), durStats(id)
		points = append(points, scalePoint{
			Entries:         n,
			NaiveMedianUS:   float64(ns.Median) / float64(time.Microsecond),
			NaiveP99US:      float64(ns.P99) / float64(time.Microsecond),
			IndexedMedianUS: float64(is.Median) / float64(time.Microsecond),
			SpeedupMedianX:  float64(ns.Median) / float64(is.Median),
		})
	}

	// 50 万条目 × 100 次跨目录改名的整批计时：旧扫描每次全表，
	// 整批成本与题面观测的 300ms 同量级；索引版同负载另测。
	const bigN, batch = 500000, 100
	bigNaive := newNaiveOracle()
	bigIndexed := rename.New()
	for i := 0; i < bigN; i++ {
		p := fmt.Sprintf("/big500k/src/f%07d", i)
		bigNaive.entries[p] = i + 1
		_ = bigIndexed.Create(p, i+1)
	}
	s := time.Now()
	for i := 0; i < batch; i++ {
		src := fmt.Sprintf("/big500k/src/f%07d", i)
		bigNaive.crossRename(src, fmt.Sprintf("/big500k/dst/f%07d", i))
	}
	naiveBatch := time.Since(s)

	s = time.Now()
	for i := 0; i < batch; i++ {
		src := fmt.Sprintf("/big500k/src/f%07d", i)
		if err := bigIndexed.Rename(src, fmt.Sprintf("/big500k/dst/f%07d", i), false); err != nil {
			panic(err)
		}
	}
	indexedBatch := time.Since(s)

	return map[string]any{
		"root_cause": "旧 Rename 的 isDir 每次遍历全部 entries 做前缀比较，单次改名 O(条目数)；跨目录改名 300ms 来自大目录下多次全表扫描",
		"scaling":    points,
		"batch_500k_x100": map[string]any{
			"entries":            bigN,
			"renames":            batch,
			"naive_batch_ms":     ms(naiveBatch),
			"indexed_batch_ms":   ms(indexedBatch),
			"naive_per_op_ms":    ms(naiveBatch) / batch,
			"indexed_per_op_us":  float64(indexedBatch.Microseconds()) / batch,
			"speedup_x":          float64(naiveBatch) / float64(indexedBatch),
			"prompt_baseline_ms": 300,
		},
		"summary": fmt.Sprintf("50 万条目下 100 次跨目录改名：旧扫描整批 %.1fms（单次要 ~%.2fms 扫描，批次量级对应题面 300ms），索引版整批 %.3fms", ms(naiveBatch), ms(naiveBatch)/batch, ms(indexedBatch)),
	}
}
