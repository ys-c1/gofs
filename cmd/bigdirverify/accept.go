package main

import (
	"fmt"
	"math/rand"
	"runtime"
	"syscall"
	"time"

	"gofs/internal/bigdir"
	"gofs/internal/model"
)

// peakRSSMB 返回当前进程历史峰值常驻内存（Linux rusage Maxrss，单位 KB）。
func peakRSSMB() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return -1
	}
	return float64(ru.Maxrss) / 1024.0
}

func heapAllocMB() float64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.HeapAlloc) / (1 << 20)
}

// runAccept 在题面规模上核对 bigdir 的全部硬性指标。
func runAccept() *Report {
	r := newReport("accept", map[string]any{
		"entries":          bigdir.TargetEntries,
		"delete_half":      bigdir.TargetEntries / 2,
		"lookup_budget_ms": bigdir.LookupBudget.Milliseconds(),
		"chain_limit":      bigdir.MaxChainLimit,
		"memory_budget_mb": bigdir.MemoryBudget >> 20,
		"seed":             bigdir.DefaultOptions().Seed,
	})
	start := time.Now()

	d := bigdir.New()
	loadStart := time.Now()
	for i := 0; i < bigdir.TargetEntries; i++ {
		if err := d.Create(bigdir.EntryName(i), 1000+i); err != nil {
			panic(fmt.Sprintf("accept load %d: %v", i, err))
		}
	}
	loadS := time.Since(loadStart).Seconds()
	runtime.GC()
	fullStats := d.Stats()
	fullRSS := peakRSSMB()

	r.add(Gate{
		Name:        "full_count_500000",
		Requirement: "单个目录装载到 500000 项边界",
		Threshold:   "Len == 500000",
		Measured:    float64(fullStats.Len),
		Unit:        "entries",
		Pass:        fullStats.Len == bigdir.TargetEntries,
		Hard:        true,
		Detail:      fmt.Sprintf("装载耗时 %.2fs", loadS),
	})
	r.add(Gate{
		Name:        "chain_full_under_40",
		Requirement: "满载最长链不超过 40",
		Threshold:   fmt.Sprintf("MaxChain <= 40（结构上限 %d）", d.ChainCap()),
		Measured:    float64(fullStats.MaxChain),
		Unit:        "nodes",
		Pass:        fullStats.MaxChain <= bigdir.MaxChainLimit && fullStats.MaxChain <= d.ChainCap(),
		Hard:        true,
		Detail:      fmt.Sprintf("子表 %d 张，最大深度 %d", fullStats.SubTables, fullStats.MaxDepth),
	})
	r.add(Gate{
		Name:        "memory_accounted_under_128mb",
		Requirement: "目录结构自身记账内存不超过 128MB",
		Threshold:   "AccountedBytes <= 128 MiB",
		Measured:    float64(fullStats.AccountedBytes) / (1 << 20),
		Unit:        "MB",
		Pass:        fullStats.AccountedBytes <= bigdir.MemoryBudget,
		Hard:        true,
		Detail:      fmt.Sprintf("HeapAlloc=%.1fMB", heapAllocMB()),
	})
	r.add(Gate{
		Name:        "process_peak_rss_under_128mb",
		Requirement: "验收进程峰值 RSS 不超过 128MB（强口径）",
		Threshold:   "rusage Maxrss <= 128 MB",
		Measured:    fullRSS,
		Unit:        "MB",
		Pass:        fullRSS <= float64(bigdir.MemoryBudget>>20),
		Hard:        true,
		Detail:      "含 Go 运行时与测试/验证程序自身",
	})

	// 删除前一半。
	delStart := time.Now()
	for i := 0; i < bigdir.TargetEntries/2; i++ {
		if err := d.Delete(bigdir.EntryName(i)); err != nil {
			panic(fmt.Sprintf("accept delete %d: %v", i, err))
		}
	}
	delS := time.Since(delStart).Seconds()
	runtime.GC()
	halfStats := d.Stats()
	halfRSS := peakRSSMB()
	r.add(Gate{
		Name:        "after_delete_half_count",
		Requirement: "删除一半后剩 250000 项",
		Threshold:   "Len == 250000",
		Measured:    float64(halfStats.Len),
		Unit:        "entries",
		Pass:        halfStats.Len == bigdir.TargetEntries/2,
		Hard:        true,
		Detail:      fmt.Sprintf("删除耗时 %.2fs", delS),
	})
	r.add(Gate{
		Name:        "chain_after_delete_half_under_40",
		Requirement: "删除一半后最长链不超过 40（事故场景的直接回归门）",
		Threshold:   "MaxChain <= 40",
		Measured:    float64(halfStats.MaxChain),
		Unit:        "nodes",
		Pass:        halfStats.MaxChain <= bigdir.MaxChainLimit && halfStats.MaxChain <= d.ChainCap(),
		Hard:        true,
		Detail: fmt.Sprintf("子表 %d 张（分裂 %d/合并 %d），记账 %.1fMB，峰值 RSS %.1fMB",
			halfStats.SubTables, halfStats.Splits, halfStats.Collapses,
			float64(halfStats.AccountedBytes)/(1<<20), halfRSS),
	})
	r.add(Gate{
		Name:        "memory_after_delete_under_128mb",
		Requirement: "删半后内存随真摘链回落，不被墓碑/垃圾撑住",
		Threshold:   "AccountedBytes <= 128 MiB",
		Measured:    float64(halfStats.AccountedBytes) / (1 << 20),
		Unit:        "MB",
		Pass:        halfStats.AccountedBytes <= bigdir.MemoryBudget,
		Hard:        true,
		Detail:      fmt.Sprintf("HeapAlloc=%.1fMB，进程峰值 RSS=%.1fMB", heapAllocMB(), halfRSS),
	})

	// 全量回读：存活项节点号精确，已删项全部 NotFound。
	mismatch, readErr, notFoundWrong := 0, 0, 0
	for i := bigdir.TargetEntries / 2; i < bigdir.TargetEntries; i++ {
		v, err := d.Lookup(bigdir.EntryName(i))
		if err != nil || v != 1000+i {
			mismatch++
			if err != nil {
				readErr++
			}
		}
	}
	for i := 0; i < bigdir.TargetEntries/2; i++ {
		if _, err := d.Lookup(bigdir.EntryName(i)); err != model.ErrNotFound {
			// 已删名字要么精确返回 model.ErrNotFound，要么就是一致性故障。
			if err == nil {
				notFoundWrong++
			} else {
				readErr++
			}
		}
	}
	r.add(Gate{
		Name:        "final_full_keyspace_readback",
		Requirement: "50 万次回读：存活项节点号全对、已删项全 NotFound",
		Threshold:   "mismatch == 0 且 read_error == 0 且 deleted_visible == 0",
		Measured:    float64(mismatch + readErr + notFoundWrong),
		Unit:        "bad reads",
		Pass:        mismatch == 0 && readErr == 0 && notFoundWrong == 0,
		Hard:        true,
		Detail:      fmt.Sprintf("mismatch=%d unexpected_error=%d deleted_still_visible=%d", mismatch, readErr, notFoundWrong),
	})

	// 延迟门：10 万次随机存活项查找。
	rnd := rand.New(rand.NewSource(42))
	const samples = 100000
	ds := make([]time.Duration, samples)
	for k := 0; k < samples; k++ {
		i := bigdir.TargetEntries/2 + rnd.Intn(bigdir.TargetEntries/2)
		name := bigdir.EntryName(i)
		s := time.Now()
		_, err := d.Lookup(name)
		ds[k] = time.Since(s)
		if err != nil {
			panic(err)
		}
	}
	sorted := sortedDurations(ds)
	avg := time.Duration(0)
	for _, x := range ds {
		avg += x
	}
	avg /= samples
	p50, p99, p999, maxd := percentile(sorted, 0.5), percentile(sorted, 0.99), percentile(sorted, 0.999), sorted[len(sorted)-1]
	r.add(Gate{
		Name:        "read_p99_under_2ms",
		Requirement: "查找 p99 不超过 2ms（事故时 32ms）",
		Threshold:   "p99 <= 2000 us",
		Measured:    float64(p99.Nanoseconds()) / 1000.0,
		Unit:        "us",
		Pass:        p99 <= bigdir.LookupBudget,
		Hard:        true,
		Detail: fmt.Sprintf("avg=%.4fms p50=%v p99=%.4fms p999=%.4fms max=%v",
			float64(avg.Nanoseconds())/1e6, p50,
			float64(p99.Nanoseconds())/1e6, float64(p999.Nanoseconds())/1e6, maxd),
	})
	r.add(Gate{
		Name:        "read_p999_under_2ms",
		Requirement: "99.9 分位查找同样不超过 2ms，留调度抖动余量",
		Threshold:   "p999 <= 2000 us",
		Measured:    float64(p999.Nanoseconds()) / 1000.0,
		Unit:        "us",
		Pass:        p999 <= bigdir.LookupBudget,
		Hard:        true,
		Detail:      fmt.Sprintf("max=%v（单样本，仅记录不作门）", maxd),
	})
	r.add(Gate{
		Name:        "read_avg_under_1ms",
		Requirement: "平均查找耗时留有数量级余量",
		Threshold:   "avg <= 1000 us",
		Measured:    float64(avg.Nanoseconds()) / 1000.0,
		Unit:        "us",
		Pass:        avg <= time.Millisecond,
		Hard:        true,
		Detail:      "单线程无竞争采样",
	})

	r.finalize(time.Since(start))
	return r
}
