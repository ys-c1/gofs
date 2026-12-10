// Package xattrverify 是 internal/xattr 的验收闸门：用公开 API 复现题面
// 故障场景并逐条核对上限报错、计数一致、时延、内存、并发与边界长稳。
package xattrverify

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gofs/internal/model"
	"gofs/internal/xattr"
)

// 验收判据常量，全部来自题目最终要求。
const (
	// StoryMaxAttrs 是题面复现场景里单节点的属性上限（已设 2 个，第 3 个必须报错）。
	StoryMaxAttrs = 2
	// LatencyLimit 单次读/写耗时上限。
	LatencyLimit = time.Millisecond
	// MemoryLimit 常驻内存上限（32MB）。
	MemoryLimit int64 = 32 << 20
	// LatencySamples 延迟闸门采样次数。
	LatencySamples = 20000
	// ChurnRounds 属性数边界上的长期往返轮数。
	ChurnRounds = 12000
	// ConcWorkers / ConcMax 并发闸门的 worker 数与每节点上限。
	ConcWorkers = 64
	ConcMax     = 16
	// MemNodes/MemPerNode/MemValueBytes 内存闸门的代表性负载规模。
	MemNodes       = 4000
	MemPerNode     = 8
	MemValueBytes  = 64
	latencyMeanMax = 250 * time.Microsecond
)

// Gate 是一条验收闸门的实测结果。
type Gate struct {
	Name      string `json:"name"`
	Criterion string `json:"criterion"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
}

// Report 是一次验收的完整报告。
type Report struct {
	GeneratedAt time.Time `json:"generatedAt"`
	Pass        bool      `json:"pass"`
	Gates       []Gate    `json:"gates"`
}

// RunAcceptance 执行全部验收闸门；任一条不过则 Report.Pass 为 false。
// 全部检查只通过 Store 的公开行为进行，不依赖替身实现。
func RunAcceptance() (*Report, error) {
	rep := &Report{GeneratedAt: time.Now()}
	rep.Gates = append(rep.Gates, gateStoryRepro())
	rep.Gates = append(rep.Gates, gateCountOracle())
	rep.Gates = append(rep.Gates, gateLatency())
	rep.Gates = append(rep.Gates, gateConcurrency())
	rep.Gates = append(rep.Gates, gateBoundaryChurn())
	rep.Gates = append(rep.Gates, gateMemory())
	for _, g := range rep.Gates {
		if !g.Pass {
			rep.Pass = false
			return rep, nil
		}
	}
	rep.Pass = true
	return rep, nil
}

// FormatReport 把报告渲染成可读文本。
func FormatReport(rep *Report) string {
	var b strings.Builder
	b.WriteString("xattr 扩展属性验收报告\n")
	b.WriteString("======================\n")
	for i, g := range rep.Gates {
		mark := "[PASS]"
		if !g.Pass {
			mark = "[FAIL]"
		}
		fmt.Fprintf(&b, "%d. %s %s\n", i+1, mark, g.Name)
		fmt.Fprintf(&b, "   判据：%s\n", g.Criterion)
		fmt.Fprintf(&b, "   实测：%s\n", g.Actual)
	}
	if rep.Pass {
		b.WriteString("\n全部闸门通过 = PASS\n")
	} else {
		b.WriteString("\n存在闸门未通过 = FAIL\n")
	}
	return b.String()
}

// RunCLI 运行验收并把文本报告写到 out；--json=<path> 时额外写 JSON 报告。
// 返回进程退出码：全部通过为 0，否则为 1，参数错误为 2。
func RunCLI(out io.Writer, args []string) int {
	fs := flag.NewFlagSet("xattrverify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonPath := fs.String("json", "", "把 JSON 报告写入指定路径；留空则只输出文本报告")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(out, "参数错误：%v\n", err)
		return 2
	}
	rep, err := RunAcceptance()
	if err != nil {
		fmt.Fprintf(out, "验收运行失败：%v\n", err)
		return 1
	}
	fmt.Fprint(out, FormatReport(rep))
	if *jsonPath != "" {
		raw, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			fmt.Fprintf(out, "序列化 JSON 失败：%v\n", merr)
			return 1
		}
		if werr := writeJSONFile(*jsonPath, raw); werr != nil {
			fmt.Fprintf(out, "写 JSON 报告失败：%v\n", werr)
			return 1
		}
	}
	if !rep.Pass {
		return 1
	}
	return 0
}

func writeJSONFile(path string, raw []byte) error {
	return os.WriteFile(path, raw, 0o644)
}

func gateStoryRepro() Gate {
	s := xattr.New()
	const ino = 1
	for _, kv := range []struct{ key, val string }{{"user.a", "x"}, {"user.b", "y"}} {
		if err := s.Set(ino, kv.key, []byte(kv.val), StoryMaxAttrs); err != nil {
			return Gate{Name: "超上限明确报错且计数与实际一致", Criterion: storyCriterion, Actual: "准备两个属性失败：" + err.Error(), Pass: false}
		}
	}

	thirdErr := s.Set(ino, "user.c", []byte("z"), StoryMaxAttrs)
	thirdLimited := errors.Is(thirdErr, model.ErrNoSpace)
	_, getCErr := s.Get(ino, "user.c")
	cMissing := errors.Is(getCErr, model.ErrNotFound)
	countAfterReject := s.Count(ino)
	listAfterReject := s.List(ino)

	// 上限处覆盖已有键必须成功且不增加计数。
	overwriteErr := s.Set(ino, "user.a", []byte("new"), StoryMaxAttrs)
	gotA, getAErr := s.Get(ino, "user.a")
	overwriteValueOK := getAErr == nil && string(gotA) == "new"
	countAfterOverwrite := s.Count(ino)

	// 删除释放名额后，新键可以补位。
	removeErr := s.Remove(ino, "user.b")
	reuseErr := s.Set(ino, "user.c", []byte("z"), StoryMaxAttrs)
	countFinal := s.Count(ino)
	gotC, getCErr2 := s.Get(ino, "user.c")
	reuseReadable := getCErr2 == nil && string(gotC) == "z"

	pass := thirdLimited && cMissing &&
		countAfterReject == StoryMaxAttrs &&
		equalStrings(listAfterReject, []string{"user.a", "user.b"}) &&
		overwriteErr == nil && overwriteValueOK && countAfterOverwrite == StoryMaxAttrs &&
		removeErr == nil && reuseErr == nil && reuseReadable && countFinal == StoryMaxAttrs
	actual := fmt.Sprintf(
		"第3个 Set 错误=%v（期望 ErrNoSpace）；Get user.c 错误=%v（期望 ErrNotFound）；拒绝后 Count=%d List=%v；"+
			"覆盖 user.a 后值=%q Count=%d；删 user.b 并补 user.c 后 Count=%d，user.c 可读=%v",
		thirdErr, getCErr, countAfterReject, listAfterReject, string(gotA), countAfterOverwrite, countFinal, reuseReadable)
	return Gate{Name: "超上限明确报错且计数与实际一致", Criterion: storyCriterion, Actual: actual, Pass: pass}
}

const storyCriterion = "单节点上限 2：第 3 个不同属性必须返回 model.ErrNoSpace 且不可读；Count==实际键数；覆盖不占名额；删除后可补位"

// gateCountOracle 用一份独立的期望表作为预言机，对多节点混合操作逐拍核对。
func gateCountOracle() Gate {
	s := xattr.New()
	want := map[int]map[string][]byte{}
	rng := rand.New(rand.NewSource(20261211))
	const max = 5
	ops := 4000
	mismatches := 0
	for step := 0; step < ops; step++ {
		ino := 1 + rng.Intn(4)
		m := want[ino]
		if m == nil {
			m = map[string][]byte{}
			want[ino] = m
		}
		key := fmt.Sprintf("k%02d", rng.Intn(12)) // 12 个候选键，上限 5，制造覆盖/删除/超限
		switch rng.Intn(4) {
		case 0, 1: // 写（新键或覆盖）
			val := []byte(fmt.Sprintf("v-%d-%d", step, rng.Intn(1024)))
			err := s.Set(ino, key, val, max)
			_, exists := m[key]
			if !exists && len(m) >= max {
				if !errors.Is(err, model.ErrNoSpace) {
					mismatches++
				}
				continue
			}
			if err != nil {
				mismatches++
				continue
			}
			cp := append([]byte(nil), val...)
			m[key] = cp
		case 2: // 删
			if err := s.Remove(ino, key); err != nil {
				if _, ok := m[key]; ok {
					mismatches++
				}
				continue
			}
			delete(m, key)
			if len(m) == 0 {
				delete(want, ino)
			}
		case 3: // 读核对
			got, err := s.Get(ino, key)
			exp, ok := m[key]
			if ok {
				if err != nil || !equalBytes(got, exp) {
					mismatches++
				}
			} else if !errors.Is(err, model.ErrNotFound) {
				mismatches++
			}
		}
		if !reconcile(s, want) {
			mismatches++
		}
	}
	pass := mismatches == 0 && reconcile(s, want)
	actual := fmt.Sprintf("%d 拍随机写/覆盖/删/读，跨 4 个节点；Count 与 List/期望表逐拍核对，不一致 %d 次；终态节点数 %d",
		ops, mismatches, len(want))
	return Gate{Name: "计数与实际始终一致", Criterion: "任意操作序列后 Count(ino)==len(List(ino))==期望表键数，且每个键可读值一致", Actual: actual, Pass: pass}
}

// reconcile 核对 Store 与期望表完全一致（键集合与值）。
// 测试负载只使用 ino 1..4，逐节点通过公开 API 黑盒核对。
func reconcile(s *xattr.Store, want map[int]map[string][]byte) bool {
	for ino := 1; ino <= 4; ino++ {
		wantM := want[ino]
		gotKeys := s.List(ino)
		if s.Count(ino) != len(wantM) || len(gotKeys) != len(wantM) {
			return false
		}
		wantKeys := make([]string, 0, len(wantM))
		for k := range wantM {
			wantKeys = append(wantKeys, k)
		}
		sort.Strings(wantKeys)
		if !equalStrings(gotKeys, wantKeys) {
			return false
		}
		for k, exp := range wantM {
			got, err := s.Get(ino, k)
			if err != nil || !equalBytes(got, exp) {
				return false
			}
		}
	}
	return true
}

func gateLatency() Gate {
	s := xattr.New()
	const ino = 1
	const capKeys = 1024
	// 预热：填满并进入覆盖稳态，同时让指令缓存/分配器热起来。
	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("k%04d", i%capKeys)
		_ = s.Set(ino, k, []byte("warmup-value"), capKeys)
		_, _ = s.Get(ino, k)
	}

	setD := make([]time.Duration, 0, LatencySamples)
	getD := make([]time.Duration, 0, LatencySamples)
	for i := 0; i < LatencySamples; i++ {
		k := fmt.Sprintf("k%04d", i%capKeys)
		val := []byte(fmt.Sprintf("value-%08d", i))
		t0 := time.Now()
		_ = s.Set(ino, k, val, capKeys)
		setD = append(setD, time.Since(t0))

		t0 = time.Now()
		_, _ = s.Get(ino, k)
		getD = append(getD, time.Since(t0))
	}

	setP99 := percentileDuration(setD, 0.99)
	getP99 := percentileDuration(getD, 0.99)
	setMean := meanDuration(setD)
	getMean := meanDuration(getD)
	pass := setP99 <= LatencyLimit && getP99 <= LatencyLimit &&
		setMean <= latencyMeanMax && getMean <= latencyMeanMax
	actual := fmt.Sprintf("各 %d 次稳态读写：Set p50=%v p99=%v max=%v 均值=%v；Get p50=%v p99=%v max=%v 均值=%v；闸门 p99≤%v、均值≤%v",
		LatencySamples,
		percentileDuration(setD, 0.50), setP99, maxDuration(setD), setMean,
		percentileDuration(getD, 0.50), getP99, maxDuration(getD), getMean,
		LatencyLimit, latencyMeanMax)
	return Gate{Name: "读写耗时不超过 1ms", Criterion: "边界稳态下单次 Set/Get 的 p99 ≤ 1ms，均值远低于 1ms", Actual: actual, Pass: pass}
}

func gateConcurrency() Gate {
	s := xattr.New()
	const ino = 1
	var wg sync.WaitGroup
	var accountingMu sync.Mutex
	successValue := map[string]string{}
	successes, limitErrs, otherErrs := 0, 0, 0

	for w := 0; w < ConcWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				key := fmt.Sprintf("w%02d-k%02d", w, i) // 64*8=512 个互不相同的键
				val := fmt.Sprintf("v-%d-%d", w, i)
				err := s.Set(ino, key, []byte(val), ConcMax)
				accountingMu.Lock()
				switch {
				case err == nil:
					successes++
					successValue[key] = val
				case errors.Is(err, model.ErrNoSpace):
					limitErrs++
				default:
					otherErrs++
				}
				accountingMu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	badReads := 0
	for key, want := range successValue {
		got, err := s.Get(ino, key)
		if err != nil || string(got) != want {
			badReads++
		}
	}
	count := s.Count(ino)
	keys := s.List(ino)

	// 同一热键被多 goroutine 并发覆盖：所有写都应成功，最终值必须是某个写入值，计数不变。
	const hotIno = 2
	if err := s.Set(hotIno, "hot", []byte("init"), 4); err != nil {
		return Gate{Name: "并发设置结果一致", Criterion: concurrencyCriterion, Actual: "热键初始化失败：" + err.Error(), Pass: false}
	}
	tagSet := map[string]bool{}
	var hotWG sync.WaitGroup
	for w := 0; w < 32; w++ {
		tag := fmt.Sprintf("tag-%02d", w)
		tagSet[tag] = true
		hotWG.Add(1)
		go func(tag string) {
			defer hotWG.Done()
			for i := 0; i < 100; i++ {
				_ = s.Set(hotIno, "hot", []byte(tag), 4)
			}
		}(tag)
	}
	hotWG.Wait()
	hotGot, hotErr := s.Get(hotIno, "hot")
	hotConsistent := hotErr == nil && tagSet[string(hotGot)]
	hotCount := s.Count(hotIno)

	pass := otherErrs == 0 &&
		successes == ConcMax && limitErrs == ConcWorkers*8-ConcMax &&
		count == ConcMax && len(keys) == ConcMax && badReads == 0 &&
		hotConsistent && hotCount == 1
	actual := fmt.Sprintf("512 个唯一键并发抢 %d 名额：成功 %d（期望 %d）、超限 %d（期望 %d）、其他错误 %d；"+
		"Count=%d List=%d；成功键回读不一致 %d；32 goroutine×100 次覆盖同一热键后值=%q（属某次写入），热节点 Count=%d",
		ConcMax, successes, ConcMax, limitErrs, ConcWorkers*8-ConcMax, otherErrs,
		count, len(keys), badReads, string(hotGot), hotCount)
	return Gate{Name: "并发设置结果一致", Criterion: concurrencyCriterion, Actual: actual, Pass: pass}
}

const concurrencyCriterion = "64 goroutine 并发写 512 个不同键、上限 16：恰好 16 个成功且全部可读回原值，其余明确 ErrNoSpace；Count 与 List 一致；同键并发覆盖不撕裂"

func gateBoundaryChurn() Gate {
	s := xattr.New()
	const ino = 3
	const max = 8
	keys := make([]string, max)
	for i := range keys {
		keys[i] = fmt.Sprintf("b%02d", i)
		if err := s.Set(ino, keys[i], []byte("seed"), max); err != nil {
			return Gate{Name: "边界长期运行不退化", Criterion: churnCriterion, Actual: "初始化失败：" + err.Error(), Pass: false}
		}
	}

	before := windowLatency(s, ino, keys, max, 3000)
	var msBefore runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&msBefore)

	driftChecks := 0
	drift := 0
	for r := 0; r < ChurnRounds; r++ {
		idx := r % max
		if r%2 == 0 {
			if err := s.Set(ino, keys[idx], []byte(fmt.Sprintf("v-%d", r)), max); err != nil {
				drift++
			}
		} else {
			if err := s.Remove(ino, keys[idx]); err != nil {
				drift++
			}
			nk := fmt.Sprintf("r%06d", r)
			if err := s.Set(ino, nk, []byte("x"), max); err != nil {
				drift++
			}
			keys[idx] = nk
		}
		if r%500 == 0 {
			driftChecks++
			if s.Count(ino) != max || len(s.List(ino)) != max {
				drift++
			}
		}
	}

	after := windowLatency(s, ino, keys, max, 3000)
	runtime.GC()
	runtime.GC()
	var msAfter runtime.MemStats
	runtime.ReadMemStats(&msAfter)
	heapGrowth := int64(msAfter.HeapAlloc) - int64(msBefore.HeapAlloc)
	if heapGrowth < 0 {
		heapGrowth = 0
	}

	finalOK := s.Count(ino) == max && len(s.List(ino)) == max
	// 每个当前键都必须可读。
	unreadable := 0
	for _, k := range s.List(ino) {
		if _, err := s.Get(ino, k); err != nil {
			unreadable++
		}
	}
	// 退化判据：两端 p99 都在 1ms 内，且稳态 p50 没有数量级级别的恶化。
	noLatencyDegrade := before.p99 <= LatencyLimit && after.p99 <= LatencyLimit &&
		after.p50 <= before.p50*4+100*time.Nanosecond
	noMemLeak := heapGrowth <= 4<<20
	pass := drift == 0 && finalOK && unreadable == 0 && noLatencyDegrade && noMemLeak
	actual := fmt.Sprintf("%d 轮边界往返（覆盖/删除+新键交替），周期核对 %d 次；异常/漂移 %d；终态 Count=%d；不可读键 %d；"+
		"扰动窗口 p50/p99 前=%v/%v 后=%v/%v；强制 GC 后堆增长 %d KiB",
		ChurnRounds, driftChecks, drift, s.Count(ino), unreadable,
		before.p50, before.p99, after.p50, after.p99, heapGrowth/1024)
	return Gate{Name: "属性数边界长期运行不退化", Criterion: churnCriterion, Actual: actual, Pass: pass}
}

const churnCriterion = "在上限 8 处连续 12000 轮覆盖与删旧增新：计数恒为 8、键全部可读、延迟 p99 始终 ≤1ms 且无明显恶化、堆不持续增长"

type latencyWindow struct{ p50, p99 time.Duration }

func windowLatency(s *xattr.Store, ino int, keys []string, max, rounds int) latencyWindow {
	ds := make([]time.Duration, 0, rounds)
	for i := 0; i < rounds; i++ {
		k := keys[i%len(keys)]
		t0 := time.Now()
		_ = s.Set(ino, k, []byte(fmt.Sprintf("w-%d", i)), max)
		ds = append(ds, time.Since(t0))
	}
	return latencyWindow{p50: percentileDuration(ds, 0.5), p99: percentileDuration(ds, 0.99)}
}

func gateMemory() Gate {
	s := xattr.New()
	for n := 0; n < MemNodes; n++ {
		ino := n + 1
		for a := 0; a < MemPerNode; a++ {
			key := fmt.Sprintf("attr-%04d-%02d", n, a)
			val := make([]byte, MemValueBytes)
			for j := range val {
				val[j] = byte((n*31 + a*7 + j) & 0xff)
			}
			if err := s.Set(ino, key, val, MemPerNode); err != nil {
				return Gate{Name: "内存不超过 32MB", Criterion: memoryCriterion, Actual: "装载负载失败：" + err.Error(), Pass: false}
			}
		}
	}
	// 先核对负载确实在表中（同时让 s 的存活期延伸到后续测量）。
	totalAttrs := 0
	for n := 0; n < MemNodes; n++ {
		totalAttrs += s.Count(n + 1)
	}
	if totalAttrs != MemNodes*MemPerNode {
		return Gate{Name: "内存不超过 32MB", Criterion: memoryCriterion,
			Actual: fmt.Sprintf("负载属性数不符：%d vs %d", totalAttrs, MemNodes*MemPerNode), Pass: false}
	}
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	heapAlloc := int64(ms.HeapAlloc)
	rss := CurrentRSSBytes()
	peak := PeakRSSBytes()
	// 闸门以 Go 存活堆为准（在 -race 测试进程里也稳定）；RSS/峰值仅作实测披露。
	pass := heapAlloc <= MemoryLimit
	actual := fmt.Sprintf("负载 %d 节点 × %d 属性（值 %d B，共 %d 属性，表内核对 %d）：GC 后 HeapAlloc=%.2f MiB（闸门 ≤32 MiB）；"+
		"进程 VmRSS=%.2f MiB；历史峰值 RSS=%.2f MiB",
		MemNodes, MemPerNode, MemValueBytes, MemNodes*MemPerNode, totalAttrs,
		float64(heapAlloc)/1024/1024, float64(rss)/1024/1024, float64(peak)/1024/1024)
	// 防止编译器把只在测量前使用的 Store 提前判死、让 GC 回收被测负载。
	runtime.KeepAlive(s)
	return Gate{Name: "内存不超过 32MB", Criterion: memoryCriterion, Actual: actual, Pass: pass}
}

const memoryCriterion = "4000 节点 × 8 属性 × 64B 值（32000 属性）下，GC 后存活堆 HeapAlloc ≤ 32MB"

// ---- 小工具 ----

func percentileDuration(ds []time.Duration, q float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func meanDuration(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	var sum int64
	for _, d := range ds {
		sum += int64(d)
	}
	return time.Duration(sum / int64(len(ds)))
}

func maxDuration(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		if d > m {
			m = d
		}
	}
	return m
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
