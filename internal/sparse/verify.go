package sparse

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Gate 是一条验收闸门的实测结果。
type Gate struct {
	Name      string `json:"name"`
	Criterion string `json:"criterion"`
	Actual    string `json:"actual"`
	Pass      bool   `json:"pass"`
}

// Report 是一次验收的报告。
type Report struct {
	GeneratedAt time.Time `json:"generatedAt"`
	Gates       []Gate    `json:"gates"`
	Pass        bool      `json:"pass"`
}

const (
	ticketOldBytes  int64 = 8_000_000_000
	ticketUsedBytes int64 = 1_000_000
	ticketBlockSize       = 4096
)

// RunAcceptance 执行全部验收并返回报告；任何一条闸门不过时 Pass=false。
func RunAcceptance() (*Report, error) {
	rep := &Report{GeneratedAt: time.Now()}

	// 1) 占用与真实一致：8GB 空洞文件只写 1MB。
	sys, err := NewSystem(8 << 30)
	if err != nil {
		return nil, err
	}
	f, err := sys.Create("/sparse.img", ticketOldBytes, ticketBlockSize)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(0, ticketUsedBytes); err != nil {
		return nil, err
	}
	v := f.View()
	mapped := MappedBytes(v.Logical, v.BlockSize)
	consistent := v.Used == ticketUsedBytes && v.Used == Used(v.Extents) && sys.Usage() == ticketUsedBytes
	rep.Gates = append(rep.Gates, Gate{
		Name:      "占用与真实一致",
		Criterion: "8GB 空洞文件逻辑大小 8GB，实际占用取区间并集",
		Actual: fmt.Sprintf("逻辑 %d 字节；旧口径映射 %d 字节；真实占用 %d 字节；空洞比例 %.4f",
			v.Logical, mapped, v.Used, f.Sparsity()),
		Pass: consistent,
	})

	// 2) 删除后 5 秒内回收。
	begin := time.Now()
	freed, err := sys.Delete("/sparse.img")
	if err != nil {
		return nil, err
	}
	reclaimElapsed := time.Since(begin)
	sysUsed := sys.Usage()
	// 延迟回收路径也必须 ≤5s。
	r, err := NewReclaimer(ReclaimDeadline)
	if err != nil {
		return nil, err
	}
	_ = r.Schedule(Pending{Path: "/sparse.img", Bytes: freed, At: begin})
	due := r.Due(begin.Add(ReclaimDeadline))
	reclaimOK := sysUsed == 0 && freed == ticketUsedBytes && len(due) == 1 && reclaimElapsed <= ReclaimDeadline
	rep.Gates = append(rep.Gates, Gate{
		Name:      "删除后 5 秒内回收",
		Criterion: "删除返回即清零；延迟回收时限 ≤5s 且到点必回收",
		Actual: fmt.Sprintf("同步回收 %d 字节，耗时 %v；删除后占用 %d；延迟队列时限 %v 到期回收 %d 笔；回收率 %.2f%%",
			freed, reclaimElapsed, sysUsed, r.Deadline(), len(due), sys.ReclaimRate()*100),
		Pass: reclaimOK,
	})

	// 3) 统计耗时 ≤10ms（大量文件/区间下取最坏值）。
	lat, err := measureStatsLatency()
	if err != nil {
		return nil, err
	}
	rep.Gates = append(rep.Gates, Gate{
		Name:      "统计耗时不超过 10ms",
		Criterion: "256 文件 × 32 区间下全量占用统计墙钟最坏值 ≤10ms",
		Actual:    fmt.Sprintf("最坏 %v（50 次采样）", lat),
		Pass:      lat <= StatsLatencyLimit,
	})

	// 4) 读到的一致：并发读者拿到的视图自洽。
	bad, checks, err := measureReadConsistency()
	if err != nil {
		return nil, err
	}
	rep.Gates = append(rep.Gates, Gate{
		Name:      "读到的一致",
		Criterion: "写删进行时读者拿到的 View：Used == Used(Extents) 且非负",
		Actual:    fmt.Sprintf("并发读校验 %d 次，不自洽 %d 次", checks, bad),
		Pass:      bad == 0,
	})

	// 5) 0.95 空洞边界长期运行不异常。
	drift, rounds, err := measureBoundaryLongRun()
	if err != nil {
		return nil, err
	}
	rep.Gates = append(rep.Gates, Gate{
		Name:      "0.95 空洞边界长稳",
		Criterion: "100GB 逻辑、5GB 占用（0.95）下 2 万轮写删占用与比例不漂移",
		Actual:    fmt.Sprintf("%d 轮，占用漂移 %d 字节", rounds, drift),
		Pass:      drift == 0,
	})

	// 6) 并发删除时统计计数正确。
	mismatch, ops, err := measureConcurrentDelete()
	if err != nil {
		return nil, err
	}
	rep.Gates = append(rep.Gates, Gate{
		Name:      "并发删除计数正确",
		Criterion: "16 协程 × 200 轮写删后：占用 0、残留 0、回收率 100%、缓存与重算一致",
		Actual:    fmt.Sprintf("%d 次写删，记账不一致 %d 次", ops, mismatch),
		Pass:      mismatch == 0,
	})

	rep.Pass = true
	for _, g := range rep.Gates {
		if !g.Pass {
			rep.Pass = false
		}
	}
	return rep, nil
}

func measureStatsLatency() (time.Duration, error) {
	sys, err := NewSystem(1 << 40)
	if err != nil {
		return 0, err
	}
	const files = 256
	const extentsPerFile = 32
	for i := 0; i < files; i++ {
		f, err := sys.Create(fmt.Sprintf("/f%d", i), 8<<30, 4096)
		if err != nil {
			return 0, err
		}
		for j := 0; j < extentsPerFile; j++ {
			if _, err := f.Write(int64(j)*1<<20, 4096); err != nil {
				return 0, err
			}
		}
	}
	var worst time.Duration
	for i := 0; i < 50; i++ {
		_, d := sys.UsageTimed()
		if d > worst {
			worst = d
		}
	}
	return worst, nil
}

func measureReadConsistency() (bad, checks int64, err error) {
	sys, e := NewSystem(1 << 40)
	if e != nil {
		return 0, 0, e
	}
	f, e := sys.Create("/hot", 8<<30, 4096)
	if e != nil {
		return 0, 0, e
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	var badCount, checkCount atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5000; i++ {
			_, _ = f.Write(int64(i%1024)*4096, 4096)
			if i%3 == 0 {
				_, _ = f.Free(int64((i-1)%1024)*4096, 4096)
			}
		}
		stop.Store(true)
	}()
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				v := f.View()
				checkCount.Add(1)
				if v.Used < 0 || v.Used != Used(v.Extents) {
					badCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	return badCount.Load(), checkCount.Load(), nil
}

func measureBoundaryLongRun() (drift int64, rounds int, err error) {
	const logical = int64(100 << 30)
	const usedTarget = logical / 20
	const bs = 4096
	sys, e := NewSystem(200 << 30)
	if e != nil {
		return 0, 0, e
	}
	f, e := sys.Create("/bs", logical, bs)
	if e != nil {
		return 0, 0, e
	}
	if _, e := f.Write(0, usedTarget); e != nil {
		return 0, 0, e
	}
	rng := rand.New(rand.NewSource(42))
	const iters = 20000
	for i := 0; i < iters; i++ {
		start := rng.Int63n(usedTarget/bs) * bs
		length := int64(rng.Intn(8)+1) * bs
		if _, e := f.Free(start, length); e != nil {
			return 0, 0, e
		}
		if _, e := f.Write(start, length); e != nil {
			return 0, 0, e
		}
	}
	drift = f.Used() - usedTarget
	rounds = iters
	return drift, rounds, sys.Verify()
}

func measureConcurrentDelete() (mismatch, ops int64, err error) {
	sys, e := NewSystem(1 << 40)
	if e != nil {
		return 0, 0, e
	}
	var wg sync.WaitGroup
	var bad atomic.Int64
	var total atomic.Int64
	const goroutines = 16
	const iterations = 200
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				path := fmt.Sprintf("/g%d-%d", g, i)
				f, err := sys.Create(path, 8<<30, 4096)
				if err != nil {
					bad.Add(1)
					continue
				}
				if _, err := f.Write(int64(i)*4096, 4096); err != nil {
					bad.Add(1)
					continue
				}
				if v := f.View(); v.Used != 4096 {
					bad.Add(1)
				}
				if _, err := sys.Delete(path); err != nil {
					bad.Add(1)
				}
				total.Add(2)
			}
		}(g)
	}
	wg.Wait()
	if sys.Usage() != 0 || sys.Files() != 0 || sys.ReclaimRate() != 1 {
		bad.Add(1)
	}
	if err := sys.Verify(); err != nil {
		bad.Add(1)
	}
	return bad.Load(), total.Load(), nil
}

// WriteJSON 把报告以缩进 JSON 写入 path。
func WriteJSON(r *Report, path string) error {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// FormatReport 生成给人看的中文闸门报告。
func FormatReport(r *Report) string {
	out := "================ 空洞文件空间统计验收 ================\n"
	out += fmt.Sprintf("生成时间：%s\n\n", r.GeneratedAt.Format("2006-01-02 15:04:05"))
	for _, g := range r.Gates {
		mark := "[PASS]"
		if !g.Pass {
			mark = "[FAIL]"
		}
		out += fmt.Sprintf("%s %s\n      判据：%s\n      实测：%s\n", mark, g.Name, g.Criterion, g.Actual)
	}
	out += "\n================ 总体结论："
	if r.Pass {
		out += "全部闸门通过 = PASS ================\n"
	} else {
		out += "存在未过闸门 = FAIL ================\n"
	}
	return out
}

// RunCLI 跑验收并输出报告，返回进程退出码。
func RunCLI(w io.Writer, args []string) int {
	fs := flag.NewFlagSet("sparsecheck", flag.ContinueOnError)
	fs.SetOutput(w)
	out := fs.String("out", "artifacts/sparse-verify.json", "报告 JSON 输出路径，空串表示不写")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rep, err := RunAcceptance()
	if err != nil {
		fmt.Fprintf(w, "验收运行失败：%v\n", err)
		return 1
	}
	fmt.Fprint(w, FormatReport(rep))
	if *out != "" {
		if err := WriteJSON(rep, *out); err != nil {
			fmt.Fprintf(w, "写 JSON 失败：%v\n", err)
			return 1
		}
		fmt.Fprintf(w, "\n报告已写入 %s\n", *out)
	}
	if !rep.Pass {
		return 1
	}
	return 0
}
