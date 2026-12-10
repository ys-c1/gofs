package main

import (
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/bigdir"
)

// runLong 在 500000 项边界上做持续的“删除 + 同名重建”churn，
// 后台并发读者持续查找；按窗口统计 p99、最长链、记账内存与进程 RSS，
// 最后用每个名字最近一次写入的节点号做全量回读，验证长期不退化。
func runLong(duration time.Duration) *Report {
	r := newReport("long", map[string]any{
		"duration_s":         duration.Seconds(),
		"entries":            bigdir.TargetEntries,
		"churn_per_round":    4000,
		"window_samples":     2000,
		"background_readers": 4,
	})
	start := time.Now()

	d := bigdir.New()
	latest := make([]int, bigdir.TargetEntries)
	for i := 0; i < bigdir.TargetEntries; i++ {
		ino := 1000 + i
		latest[i] = ino
		if err := d.Create(bigdir.EntryName(i), ino); err != nil {
			panic(err)
		}
	}
	runtime.GC()

	var stop atomic.Bool
	var readerWG sync.WaitGroup
	for rd := 0; rd < 4; rd++ {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			rnd := rand.New(rand.NewSource(int64(7000 + id)))
			for !stop.Load() {
				_, _ = d.Lookup(bigdir.EntryName(rnd.Intn(bigdir.TargetEntries)))
			}
		}(rd)
	}

	var windowP99US []float64
	var accounted []int64
	var rss []float64
	maxChainSeen := 0
	countViolations := int64(0)
	round := 0
	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		round++
		rnd := rand.New(rand.NewSource(int64(round + 1)))

		// 一轮 churn：4000 个随机名字“删除后同名重建”，活项数恒为 500000。
		for k := 0; k < 4000; k++ {
			idx := rnd.Intn(bigdir.TargetEntries)
			name := bigdir.EntryName(idx)
			if err := d.Delete(name); err != nil {
				panic(fmt.Sprintf("long round %d delete idx %d: %v", round, idx, err))
			}
			ino := 3_000_000 + int64(round)*4000 + int64(k)
			latest[idx] = int(ino)
			if err := d.Create(name, int(ino)); err != nil {
				panic(fmt.Sprintf("long round %d create idx %d: %v", round, idx, err))
			}
		}

		// 窗口延迟样本。
		win := make([]time.Duration, 2000)
		wr := rand.New(rand.NewSource(int64(round + 99)))
		for k := range win {
			name := bigdir.EntryName(wr.Intn(bigdir.TargetEntries))
			s := time.Now()
			_, _ = d.Lookup(name)
			win[k] = time.Since(s)
		}
		windowP99US = append(windowP99US, float64(percentile(sortedDurations(win), 0.99).Nanoseconds())/1000.0)

		mc := d.MaxChain()
		if mc > maxChainSeen {
			maxChainSeen = mc
		}
		if d.Len() != bigdir.TargetEntries {
			countViolations++
		}
		accounted = append(accounted, d.AccountedBytes())
		rss = append(rss, peakRSSMB())
	}
	stop.Store(true)
	readerWG.Wait()
	elapsed := time.Since(start)
	runtime.GC()

	// 最终全量回读。
	mismatch := 0
	for i := 0; i < bigdir.TargetEntries; i++ {
		v, err := d.Lookup(bigdir.EntryName(i))
		if err != nil || v != latest[i] {
			mismatch++
		}
	}

	// 漂移：后 1/3 窗口记账中位数 / 前 1/3 中位数。
	third := len(accounted) / 3
	firstMed := medianInt64(accounted[:third])
	lastMed := medianInt64(accounted[len(accounted)-third:])
	drift := float64(lastMed) / float64(firstMed)
	worstP99US := 0.0
	for _, x := range windowP99US {
		if x > worstP99US {
			worstP99US = x
		}
	}
	peakRSS := peakRSSMB()

	r.add(Gate{
		Name:        "long_window_read_p99_under_2ms",
		Requirement: "每个 churn 窗口的查找 p99 都不超过 2ms，长期不退化",
		Threshold:   "max window p99 <= 2000 us",
		Measured:    worstP99US,
		Unit:        "us",
		Pass:        worstP99US <= float64(bigdir.LookupBudget.Microseconds())*1000.0,
		Hard:        true,
		Detail:      fmt.Sprintf("共 %d 个窗口，最差窗口 p99=%.4fms", len(windowP99US), worstP99US/1000.0),
	})
	r.add(Gate{
		Name:        "long_max_chain_under_40",
		Requirement: "长期 churn 全程最长链不超过 40",
		Threshold:   "MaxChain <= 40",
		Measured:    float64(maxChainSeen),
		Unit:        "nodes",
		Pass:        maxChainSeen <= bigdir.MaxChainLimit,
		Hard:        true,
	})
	r.add(Gate{
		Name:        "long_count_preserved_at_boundary",
		Requirement: "每轮同名删建后目录项数始终等于 500000",
		Threshold:   "count_violations == 0",
		Measured:    float64(countViolations),
		Unit:        "rounds",
		Pass:        countViolations == 0 && d.Len() == bigdir.TargetEntries,
		Hard:        true,
	})
	r.add(Gate{
		Name:        "long_accounted_no_drift",
		Requirement: "结构内存无长期漂移（分裂/合并与节点回收平衡）",
		Threshold:   "last_third_median / first_third_median <= 1.15",
		Measured:    drift,
		Unit:        "ratio",
		Pass:        drift <= 1.15,
		Hard:        true,
		Detail:      fmt.Sprintf("前段中位数 %.1fMB，后段中位数 %.1fMB；末轮记账 %.1fMB", float64(firstMed)/(1<<20), float64(lastMed)/(1<<20), float64(accounted[len(accounted)-1])/(1<<20)),
	})
	r.add(Gate{
		Name:        "long_peak_rss_under_128mb",
		Requirement: "长期运行进程峰值 RSS 不超过 128MB",
		Threshold:   "rusage Maxrss <= 128 MB",
		Measured:    peakRSS,
		Unit:        "MB",
		Pass:        peakRSS <= float64(bigdir.MemoryBudget>>20),
		Hard:        true,
		Detail:      fmt.Sprintf("采样 RSS 峰值 %.1fMB，窗口数 %d", maxFloat(rss), len(rss)),
	})
	r.add(Gate{
		Name:        "long_final_readback_matches_latest",
		Requirement: "长期 churn 后 50 万名字全部读到各自最近节点号",
		Threshold:   "mismatch == 0",
		Measured:    float64(mismatch),
		Unit:        "mismatches",
		Pass:        mismatch == 0,
		Hard:        true,
	})
	r.add(Gate{
		Name:        "long_duration_completed",
		Requirement: "长期场景跑满配置时长的 90%",
		Threshold:   fmt.Sprintf("elapsed >= %.0fs", duration.Seconds()*0.9),
		Measured:    elapsed.Seconds(),
		Unit:        "s",
		Pass:        elapsed >= time.Duration(float64(duration)*0.9),
		Hard:        true,
		Detail:      fmt.Sprintf("churn 轮次 %d，后台读者 4 个", round),
	})

	r.finalize(elapsed)
	return r
}

func medianInt64(xs []int64) int64 {
	cp := append([]int64(nil), xs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

func maxFloat(xs []float64) float64 {
	m := 0.0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}
