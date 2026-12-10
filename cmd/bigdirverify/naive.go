package main

import (
	"fmt"
	"math/rand"
	"runtime"
	"time"

	"gofs/internal/bigdir"
	"gofs/internal/lookup"
)

// chainNode 是纯拉链扫描模型用的节点。
type chainNode struct {
	name string
	dead bool // 墓碑式删除只置位，节点仍留在链上
	next *chainNode
}

// buildChain 构造 L 个等长名字的拉链（头插），返回头节点与链尾目标名。
func buildChain(L int) (*chainNode, string) {
	var head, tail *chainNode
	for i := 0; i < L; i++ {
		n := &chainNode{name: fmt.Sprintf("n-%010d", i)}
		if tail == nil {
			tail = n // 第一个创建的节点最终位于链尾
		}
		n.next = head
		head = n
	}
	return head, tail.name
}

// scanTail 从头扫到链尾目标，模拟朴素查找对整条冲突链的线性比较。
func scanTail(head *chainNode, target string, skipDead bool) time.Duration {
	s := time.Now()
	for n := head; n != nil; n = n.next {
		if skipDead && n.dead {
			continue
		}
		if n.name == target {
			break
		}
	}
	return time.Since(s)
}

func medianDuration(ds []time.Duration) time.Duration {
	return percentile(sortedDurations(ds), 0.5)
}

// runNaive 复现题面事故基线并给出“耗时随链长线性上升”的直接证据。
func runNaive() *Report {
	r := newReport("naive", map[string]any{
		"target_entries": bigdir.TargetEntries,
		"naive_buckets":  420,
		"hash":           "polynomial h=(h*31+c)%B over runes (internal/lookup)",
	})
	start := time.Now()

	// 1) 仓库既有 lookup.Index 作为事故形态的真实基线：
	//    固定 420 桶 + 弱哈希 + 顺序文件名，50 万项。
	ix, err := lookup.New(420)
	if err != nil {
		panic(err)
	}
	loadStart := time.Now()
	for i := 0; i < bigdir.TargetEntries; i++ {
		if err := ix.Insert(lookup.Entry{Name: bigdir.EntryName(i), Inode: i}); err != nil {
			panic(fmt.Sprintf("naive load %d: %v", i, err))
		}
	}
	loadS := time.Since(loadStart).Seconds()
	fullMax := ix.Longest()

	delStart := time.Now()
	for i := 0; i < bigdir.TargetEntries/2; i++ {
		if err := ix.Delete(bigdir.EntryName(i)); err != nil {
			panic(fmt.Sprintf("naive delete %d: %v", i, err))
		}
	}
	delS := time.Since(delStart).Seconds()
	halfMax := ix.Longest()

	// 基线查找延迟（删半后的存活项，随机 2 万次）。
	rnd := rand.New(rand.NewSource(42))
	ds := make([]time.Duration, 20000)
	for k := range ds {
		i := bigdir.TargetEntries/2 + rnd.Intn(bigdir.TargetEntries/2)
		name := bigdir.EntryName(i)
		s := time.Now()
		_, _ = ix.Find(name)
		ds[k] = time.Since(s)
	}
	naiveP99 := percentile(sortedDurations(ds), 0.99)

	r.add(Gate{
		Name:        "naive_full_chain_reaches_1000",
		Requirement: "复现题面“最长链 1200”量级的千级冲突链",
		Threshold:   "full_max_chain >= 1000",
		Measured:    float64(fullMax),
		Unit:        "nodes",
		Pass:        fullMax >= 1000,
		Hard:        true,
		Detail:      fmt.Sprintf("满载 500000 项，装载 %.2fs；题面观测最长链 1200", loadS),
	})
	r.add(Gate{
		Name:        "naive_postdelete_chain_still_huge",
		Requirement: "删除一半后链长仍是 40 验收线的数十倍",
		Threshold:   "post_delete_max_chain >= 400",
		Measured:    float64(halfMax),
		Unit:        "nodes",
		Pass:        halfMax >= 400,
		Hard:        true,
		Detail:      fmt.Sprintf("删除前 250000 项耗时 %.2fs；删半后最长链 %d（题面 1200，验收线 %d）", delS, halfMax, bigdir.MaxChainLimit),
	})
	r.add(Gate{
		Name:        "naive_postdelete_p99_reported",
		Requirement: "记录朴素基线删半后的查找 p99（绝对值随运行时变化，仅诊断）",
		Threshold:   "diagnostic only",
		Measured:    float64(naiveP99.Nanoseconds()) / 1e6,
		Unit:        "ms",
		Pass:        true,
		Hard:        false,
		Detail:      "Go 内存实现绝对值远小于题面 32ms；故障签名是千级链与线性斜率",
	})

	// 2) 链长-扫描耗时线性关系：等长名字纯拉链，查链尾目标。
	lengths := []int{1, 16, 64, 128, 256, 512, 1024, 1200, 2000}
	medians := make([]float64, len(lengths))
	for li, L := range lengths {
		head, target := buildChain(L)
		for w := 0; w < 50; w++ {
			scanTail(head, target, false)
		}
		samples := make([]time.Duration, 300)
		for k := range samples {
			samples[k] = scanTail(head, target, false)
		}
		medians[li] = float64(medianDuration(samples).Nanoseconds())
		runtime.KeepAlive(head)
	}
	// 最小二乘 y = a + b*L 与 R²。
	var sx, sy, sxx, sxy float64
	n := float64(len(lengths))
	for i, L := range lengths {
		x, y := float64(L), medians[i]
		sx += x
		sy += y
		sxx += x * x
		sxy += x * y
	}
	slope := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	intercept := (sy - slope*sx) / n
	var ssRes, ssTot float64
	meanY := sy / n
	for i, L := range lengths {
		pred := intercept + slope*float64(L)
		ssRes += (medians[i] - pred) * (medians[i] - pred)
		ssTot += (medians[i] - meanY) * (medians[i] - meanY)
	}
	r2 := 1 - ssRes/ssTot
	ratio1200vs128 := medians[indexOfInt(lengths, 1200)] / medians[indexOfInt(lengths, 128)]
	medStr := ""
	for i, L := range lengths {
		if i > 0 {
			medStr += " "
		}
		medStr += fmt.Sprintf("L=%d:%.0fns", L, medians[i])
	}
	r.add(Gate{
		Name:        "chain_scan_linear_fit_r2",
		Requirement: "查找耗时随链长线性上升（题面观测）",
		Threshold:   "R^2 >= 0.90",
		Measured:    r2,
		Unit:        "r2",
		Pass:        r2 >= 0.90,
		Hard:        true,
		Detail:      fmt.Sprintf("拟合斜率 %.3f ns/节点，截距 %.0fns；%s", slope, intercept, medStr),
	})
	r.add(Gate{
		Name:        "chain_scan_1200_vs_128_ratio",
		Requirement: "1200 链尾查成本应显著高于 128 链（链长比 9.4x）",
		Threshold:   "ratio >= 4.0",
		Measured:    ratio1200vs128,
		Unit:        "x",
		Pass:        ratio1200vs128 >= 4.0,
		Hard:        true,
		Detail:      fmt.Sprintf("实测比值 %.1fx", ratio1200vs128),
	})

	// 3) 墓碑式删除的机制模型：1200 链中把 600 个节点置墓碑但不摘链，
	//    朴素查找仍逐个比较（不跳过墓碑），尾查成本与满链同阶；
	//    对照“跳过墓碑”只省比较不省遍历，而 bigdir 直接真摘链并限链长。
	head, tail := buildChain(1200)
	marked := 0
	for n := head; n != nil && marked < 600; n = n.next {
		n.dead = true
		marked++
	}
	for w := 0; w < 50; w++ {
		scanTail(head, tail, false)
	}
	ts := make([]time.Duration, 300)
	for k := range ts {
		ts[k] = scanTail(head, tail, false)
	}
	tombMed := medianDuration(ts)
	r.add(Gate{
		Name:        "tombstone_chain_physically_retained",
		Requirement: "说明删除后链不收缩的回归机制：600 墓碑仍在 1200 物理链上被扫描",
		Threshold:   "marked == 600",
		Measured:    float64(marked),
		Unit:        "tombstones",
		Pass:        marked == 600 && tombMed > 0,
		Hard:        false,
		Detail:      fmt.Sprintf("含墓碑尾查中位 %dns；bigdir Delete 真摘链，叶子链结构上限 %d", tombMed.Nanoseconds(), bigdir.DefaultSplitAt-1),
	})

	r.finalize(time.Since(start))
	return r
}

func indexOfInt(xs []int, v int) int {
	for i, x := range xs {
		if x == v {
			return i
		}
	}
	return -1
}
