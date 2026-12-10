package path

import (
	"math"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// normalizeRefBaseline 是基线（题目原始实现）的逐段算法，只在本测试里作为
// 语义对照基准，用来证明重写后的 Normalize 在任意输入上结果一致。
func normalizeRefBaseline(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", model.ErrBadOption
	}
	parts := strings.Split(p, "/")
	var out []string
	for _, s := range parts {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(out) == 0 {
				return "", model.ErrBadOption
			}
			out = out[:len(out)-1]
		default:
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return "/", nil
	}
	return "/" + strings.Join(out, "/"), nil
}

func TestHardenedNormalizeTable(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		err  error
	}{
		{"root", "/", "/", nil},
		{"empty", "", "", model.ErrBadOption},
		{"relative", "a/b", "", model.ErrBadOption},
		{"relative-dot", "./a", "", model.ErrBadOption},
		{"double-slash", "//a//b///", "/a/b", nil},
		{"dot-segments", "/a/./b/./", "/a/b", nil},
		{"dotdot", "/a//b/./c/../d", "/a/b/d", nil},
		{"dotdot-pop", "/a/b/../../c", "/c", nil},
		{"trailing-dotdot", "/a/b/..", "/a", nil},
		{"only-dotdot-to-root", "/a/..", "/", nil},
		{"root-dotdot", "/..", "", model.ErrBadOption},
		{"escape-after-pop", "/a/../..", "", model.ErrBadOption},
		{"escape-deep", "/a/b/c/../../../..", "", model.ErrBadOption},
		{"dotfile-name", "/a/.hidden/b", "/a/.hidden/b", nil},
		{"dotdot-prefix-name", "/a/..x/b", "/a/..x/b", nil},
		{"backslash-is-name-char", `/a\b/c`, `/a\b/c`, nil},
		{"unicode", "/héllo/wörld/α", "/héllo/wörld/α", nil},
		{"canonical-unchanged", "/usr/local/bin/gofs", "/usr/local/bin/gofs", nil},
		{"many-redundant", "/./././a//b//./c/../d/e/../../f", "/a/b/f", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Normalize(tc.in)
			if err != tc.err {
				t.Fatalf("err = %v, want %v (got=%q)", err, tc.err, got)
			}
			if got != tc.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// 与基线实现逐例对照（哨兵错误用 == 比较）。
			wantRef, errRef := normalizeRefBaseline(tc.in)
			if got != wantRef || err != errRef {
				t.Fatalf("与基线语义不一致：new=(%q,%v) ref=(%q,%v)", got, err, wantRef, errRef)
			}
		})
	}
}

// TestHardenedNormalizeDifferential 用确定性随机语料做差分测试：
// 重写实现必须与基线 split 算法在所有随机路径上给出完全相同的结果/错误。
func TestHardenedNormalizeDifferential(t *testing.T) {
	rng := rand.New(rand.NewSource(20261211))
	tokens := []string{
		"", ".", "..", "a", "b", "c", "usr", "local",
		".hidden", "..x", "a.b", "x", "é", "αβ",
		strings.Repeat("n", 300),
	}
	for iter := 0; iter < 30000; iter++ {
		segs := make([]string, rng.Intn(12)+1)
		for i := range segs {
			tok := tokens[rng.Intn(len(tokens))]
			if rng.Intn(3) == 0 && len(tok) > 0 {
				tok = tok[:rng.Intn(len(tok)+1)] // 随机截断，制造边界名字
			}
			segs[i] = tok
		}
		p := strings.Join(segs, "/")
		switch rng.Intn(4) {
		case 0:
			p = "/" + p
		case 1:
			p = "/" + p + "/"
		case 2:
			p = "//" + p
		case 3:
			p = "/" + p + "//"
		}
		got, err := Normalize(p)
		want, wantErr := normalizeRefBaseline(p)
		if got != want || err != wantErr {
			t.Fatalf("差分不一致 iter=%d p=%q\nnew=(%q,%v)\nref=(%q,%v)", iter, p, got, err, want, wantErr)
		}
	}
}

// TestHardenedLongPathBoundaries 覆盖超长路径与常见长度边界，要求行为一致、
// 结果正确：实现没有固定长度上限，任何长度都不得截断或返回错误结果。
func TestHardenedLongPathBoundaries(t *testing.T) {
	lengths := []int{1, 2, 254, 255, 256, 1023, 1024, 4094, 4095, 4096, 4097, 4098, 8191, 8192, 16384, 65535, 1 << 20}
	for _, n := range lengths {
		name := strings.Repeat("a", n)
		p := "/" + name // 单段：规范形式就是自身
		got, err := Normalize(p)
		if err != nil {
			t.Fatalf("单段长度 %d 不应报错：%v", n, err)
		}
		if got != p {
			t.Fatalf("单段长度 %d 结果被改变：len(got)=%d", n, len(got))
		}
	}

	// PATH_MAX 附近逐长度扫描，边界两侧行为必须完全一致（都成功且正确）。
	for n := 4090; n <= 4102; n++ {
		p := "/dir/" + strings.Repeat("b", n)
		got, err := Normalize(p)
		if err != nil {
			t.Fatalf("边界长度 %d 报错：%v", n, err)
		}
		if want := p; got != want {
			t.Fatalf("边界长度 %d 结果不一致：want len %d got len %d", n, len(want), len(got))
		}
	}

	// 多段超长路径 + 冗余符号，规范化结果必须与基线一致。
	segCount := 5000
	var sb strings.Builder
	sb.WriteByte('/')
	for i := 0; i < segCount; i++ {
		if i > 0 {
			sb.WriteString("//")
		}
		sb.WriteString("seg")
		sb.WriteString(strings.Repeat("x", 37))
		if i%7 == 0 {
			sb.WriteString("/.")
		}
		if i%11 == 0 {
			sb.WriteString("/..")
		}
	}
	longMessy := sb.String()
	got, err := Normalize(longMessy)
	if err != nil {
		t.Fatalf("超长复杂路径不应报错：%v", err)
	}
	want, refErr := normalizeRefBaseline(longMessy)
	if refErr != nil {
		t.Fatalf("基准实现意外报错：%v", refErr)
	}
	if got != want {
		t.Fatalf("超长复杂路径与基准不一致：got len=%d want len=%d", len(got), len(want))
	}
	if strings.Contains(got, "//") || strings.Contains(got, "/./") || strings.Contains(got, "/../") {
		t.Fatalf("规范化结果仍含冗余段：%q", got[:min(200, len(got))])
	}
}

// TestHardenedCyclesFastAndClear 验证题目核心事故：环状链接必须明确报错，
// 且耗时与 maxDepth 无关——传入超大深度时也应在绕环一周内返回（10ms 上限）。
func TestHardenedCyclesFastAndClear(t *testing.T) {
	cases := []struct {
		name  string
		start string
		links map[string]string
	}{
		{"two-cycle", "/a", map[string]string{"/a": "/b", "/b": "/a"}},
		{"three-cycle", "/x", map[string]string{"/x": "/y", "/y": "/z", "/z": "/x"}},
		{"self-loop", "/loop", map[string]string{"/loop": "/loop"}},
		{"cycle-with-tail", "/entry", map[string]string{
			"/entry": "/t1", "/t1": "/c1", "/c1": "/c2", "/c2": "/c1",
		}},
		{"two-independent-cycles-a", "/p", map[string]string{
			"/p": "/q", "/q": "/p", "/r": "/s", "/s": "/r",
		}},
		{"two-independent-cycles-b", "/r", map[string]string{
			"/p": "/q", "/q": "/p", "/r": "/s", "/s": "/r",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 各种深度（含 1e6 与 MaxInt）下都必须快速、明确地报 ErrCorrupt。
			depths := []int{1, 2, 3, 5, 40, 1000, 1 << 20, math.MaxInt}
			for _, depth := range depths {
				got, err := Resolve(tc.start, tc.links, depth)
				if err != model.ErrCorrupt {
					t.Fatalf("depth=%d：成环应返回哨兵 ErrCorrupt，got=%q err=%v", depth, got, err)
				}
			}

			// 计时：取 21 次的中位数，要求远在 10ms 预算内；最大值只做防卡死守卫。
			var durs []time.Duration
			for i := 0; i < 21; i++ {
				start := time.Now()
				_, err := Resolve(tc.start, tc.links, math.MaxInt)
				durs = append(durs, time.Since(start))
				if err != model.ErrCorrupt {
					t.Fatalf("计时调用错误异常：%v", err)
				}
			}
			sorted := append([]time.Duration(nil), durs...)
			hardenSortDurations(sorted)
			median := sorted[len(sorted)/2]
			maxD := sorted[len(sorted)-1]
			t.Logf("%s cycle median=%v max=%v", tc.name, median, maxD)
			if median > 10*time.Millisecond {
				t.Fatalf("环检测中位耗时 %v 超过 10ms 上限", median)
			}
			if maxD > 100*time.Millisecond {
				t.Fatalf("环检测单次最大耗时 %v 异常（疑似退化/卡死）", maxD)
			}
		})
	}
}

func hardenSortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

// TestHardenedThreeHopWithinBudget 复现题目“3 层符号链接”的正常场景，
// 要求单次解析中位耗时不超过 1ms，并给出可核对的 ns/op 数据。
func TestHardenedThreeHopWithinBudget(t *testing.T) {
	links := make(map[string]string, 2048)
	for i := 0; i < 2000; i++ {
		links["/seed/"+hardenItoa(i)] = "/seed/target/" + hardenItoa(i)
	}
	links["/l1"] = "/l2"
	links["/l2"] = "/l3"
	links["/l3"] = "/real/final"

	want := "/real/final"
	var durs []time.Duration
	for i := 0; i < 21; i++ {
		start := time.Now()
		got, err := Resolve("/l1", links, 40)
		durs = append(durs, time.Since(start))
		if err != nil || got != want {
			t.Fatalf("三跳解析错误：got=%q err=%v want=%q", got, err, want)
		}
	}
	sorted := append([]time.Duration(nil), durs...)
	hardenSortDurations(sorted)
	median := sorted[len(sorted)/2]

	const N = 5000
	start := time.Now()
	for i := 0; i < N; i++ {
		got, err := Resolve("/l1", links, 40)
		if err != nil || got != want {
			t.Fatalf("批量解析第 %d 次错误：%q %v", i, got, err)
		}
	}
	avg := time.Since(start) / N
	t.Logf("三跳解析 median=%v avg=%v (含 map 查找与规范化)", median, avg)
	if median > time.Millisecond {
		t.Fatalf("单次中位耗时 %v 超过 1ms 上限", median)
	}
	if avg > time.Millisecond {
		t.Fatalf("平均耗时 %v 超过 1ms 上限", avg)
	}
}

func hardenItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestHardenedDepthSemantics 锁定与基线一致的深度语义与参数校验。
func TestHardenedDepthSemantics(t *testing.T) {
	// /a -> /b -> /c -> /d（3 次跟随，/d 不是链接）。
	chain := map[string]string{"/a": "/b", "/b": "/c", "/c": "/d"}

	// 历史语义：maxDepth 次循环里每次先看当前节点是否为链接，
	// 因此 depth=3 时三次都在跟随，循环结束返回 ErrCorrupt；depth=4 才能确认终点。
	if got, err := Resolve("/a", chain, 3); err != model.ErrCorrupt || got != "" {
		t.Fatalf("depth=3（恰够跟随）应报 ErrCorrupt，got=%q err=%v", got, err)
	}
	if got, err := Resolve("/a", chain, 4); err != nil || got != "/d" {
		t.Fatalf("depth=4 应解析到 /d，got=%q err=%v", got, err)
	}

	// 单跳 + 充足深度（与既有 TestResolveLoop 的用法一致）。
	if got, err := Resolve("/a", map[string]string{"/a": "/c"}, 5); err != nil || got != "/c" {
		t.Fatalf("单跳解析不对：%q %v", got, err)
	}

	// maxDepth<=0 是参数错误，且优先于路径校验。
	for _, d := range []int{0, -1, -100} {
		if _, err := Resolve("/a", chain, d); err != model.ErrBadOption {
			t.Fatalf("maxDepth=%d 应返回 ErrBadOption，got %v", d, err)
		}
	}
	// 入口路径非法同样返回哨兵错误。
	if _, err := Resolve("relative", chain, 5); err != model.ErrBadOption {
		t.Fatalf("相对入口应返回 ErrBadOption，got %v", err)
	}
	// nil 映射等价于“没有任何链接”，入口即终点。
	if got, err := Resolve("/a/b", nil, 5); err != nil || got != "/a/b" {
		t.Fatalf("nil links 应原样返回规范路径，got=%q err=%v", got, err)
	}
}

// TestHardenedConcurrentConsistency 并发解析同一只读映射，所有 goroutine
// 的结果必须与顺序期望值完全一致（配合 go test -race 使用）。
func TestHardenedConcurrentConsistency(t *testing.T) {
	links := map[string]string{
		"/chain1/a": "/chain1/b", "/chain1/b": "/chain1/c", "/chain1/c": "/chain1/end",
		"/chain2/x": "/chain2/y", "/chain2/y": "/chain2/end",
		"/cyc/a": "/cyc/b", "/cyc/b": "/cyc/a",
		"/self":       "/self",
		"/tail/entry": "/tail/mid", "/tail/mid": "/tail/c", "/tail/c": "/tail/d", "/tail/d": "/tail/c",
		"/plain": "/plain-target",
	}
	type expect struct {
		start string
		want  string
		err   error
	}
	expected := []expect{
		{"/chain1/a", "/chain1/end", nil},
		{"/chain2/x", "/chain2/end", nil},
		{"/plain", "/plain-target", nil},
		{"/chain1/missing", "/chain1/missing", nil},
		{"/cyc/a", "", model.ErrCorrupt},
		{"/self", "", model.ErrCorrupt},
		{"/tail/entry", "", model.ErrCorrupt},
	}

	const goroutines = 32
	const perG = 200
	var wg sync.WaitGroup
	errCh := make(chan string, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				for _, e := range expected {
					got, err := Resolve(e.start, links, 40)
					if err != e.err || got != e.want {
						errCh <- strings.Repeat(" ", 0) +
							"goroutine 不一致: start=" + e.start + " got=" + got +
							" err=" + err.Error() + " want=" + e.want + " wantErr=" + hardenErrString(e.err)
						return
					}
					// Normalize 并发也必须一致。
					n, nerr := Normalize("/a//b/./c/../d/" + hardenItoa((gid+i)%7))
					if nerr != nil || n != "/a/b/d/"+hardenItoa((gid+i)%7) {
						errCh <- "Normalize 并发结果异常: " + n + " " + nerr.Error()
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func hardenErrString(e error) string {
	if e == nil {
		return "<nil>"
	}
	return e.Error()
}

// TestHardenedLongRunMemoryAndStability 做真实的长循环工作负载：
// 大量混合解析（三跳链、环、4KB 长路径），校验 (1) 结果始终正确；
// (2) GC 后存活堆不显著增长（无全局缓存/泄漏）；(3) 分批延迟不随轮次退化；
// (4) 不创建 goroutine。
func TestHardenedLongRunMemoryAndStability(t *testing.T) {
	links := map[string]string{
		"/l1": "/l2", "/l2": "/l3", "/l3": "/real",
		"/cyc": "/cyc2", "/cyc2": "/cyc",
	}
	longPath := "/data/" + strings.Repeat("k", 4000)

	batches := 40
	const perBatch = 2500
	var batchDurs []time.Duration

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	goroutinesBefore := runtime.NumGoroutine()

	for b := 0; b < batches; b++ {
		start := time.Now()
		for i := 0; i < perBatch; i++ {
			switch i % 4 {
			case 0:
				got, err := Resolve("/l1", links, 40)
				if err != nil || got != "/real" {
					t.Fatalf("batch %d 三跳结果错误：%q %v", b, got, err)
				}
			case 1:
				got, err := Resolve("/cyc", links, math.MaxInt)
				if err != model.ErrCorrupt || got != "" {
					t.Fatalf("batch %d 环结果错误：%q %v", b, got, err)
				}
			case 2:
				got, err := Normalize(longPath + "//./")
				if err != nil || got != longPath {
					t.Fatalf("batch %d 长路径结果错误 len=%d err=%v", b, len(got), err)
				}
			default:
				got, err := Normalize("/a//b/./c/../d")
				if err != nil || got != "/a/b/d" {
					t.Fatalf("batch %d 普通规范化错误：%q %v", b, got, err)
				}
			}
		}
		batchDurs = append(batchDurs, time.Since(start))
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	heapGrowth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("长循环 %d 次解析完成；HeapAlloc %d -> %d（增长 %d 字节）；NumGoroutine %d -> %d",
		batches*perBatch, before.HeapAlloc, after.HeapAlloc, heapGrowth,
		goroutinesBefore, runtime.NumGoroutine())
	t.Logf("首批耗时=%v 末批耗时=%v", batchDurs[0], batchDurs[len(batchDurs)-1])

	// 8MiB 的宽松上界只用于捕获“按调用累积”的泄漏；正常情况下增长应接近 0。
	if heapGrowth > 8<<20 {
		t.Fatalf("长运行后存活堆增长 %d 字节，超过 8MiB，疑似内存泄漏/无界缓存", heapGrowth)
	}
	if runtime.NumGoroutine() > goroutinesBefore+1 {
		t.Fatalf("goroutine 数量增长：%d -> %d", goroutinesBefore, runtime.NumGoroutine())
	}

	// 退化检查：末 5 批中位耗时不得超过前 5 批中位的 5 倍（机器调度噪声留余量）。
	first := append([]time.Duration(nil), batchDurs[:5]...)
	last := append([]time.Duration(nil), batchDurs[len(batchDurs)-5:]...)
	hardenSortDurations(first)
	hardenSortDurations(last)
	if last[len(last)/2] > first[len(first)/2]*5 {
		t.Fatalf("延迟出现退化：前5批中位 %v，末5批中位 %v", first[len(first)/2], last[len(last)/2])
	}
}
