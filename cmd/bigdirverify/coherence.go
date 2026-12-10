package main

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/bigdir"
	"gofs/internal/model"
)

// runCoherence 在真实并发创建/删除/查找交错下核对“查到的节点号一致”：
// 读者读到的每个节点号都必须是该名字某次成功 Create 实际写入过的节点号
// （独立 oracle 记账），并统计竞争下的读 p99；结束后再做一轮静态阶段，
// 16 个读者并发精确回读固定映射。
func runCoherence(duration time.Duration) *Report {
	const names = 2048
	const writers = 6
	const readers = 12
	r := newReport("coherence", map[string]any{
		"duration_s": duration.Seconds(),
		"names":      names,
		"writers":    writers,
		"readers":    readers,
	})
	start := time.Now()

	d := bigdir.New()
	nameOf := func(i int) string { return fmt.Sprintf("coh-%07d", i) }
	for i := 0; i < names; i++ {
		if err := d.Create(nameOf(i), 1000+i); err != nil {
			panic(err)
		}
	}

	// oracle：每个名字被 Create 尝试写入过的全部节点号。
	// 注意必须在调用 d.Create 之前登记：Create 在锁内发布映射后即对读者可见，
	// 若在成功返回后才记账，读者可能在“映射已可见、oracle 未记账”的窗口里
	// 读到新节点号而被误判。预登记使 oracle 成为“该名字所有可能被存储的
	// 节点号”的超集（Create 竞争失败的号也在集合里，但目录绝不会返回它），
	// 因此 legal 检查仍然能抓住串名/错节点这类真正的不一致。
	var oracleMu sync.Mutex
	assigned := make(map[string]map[int]struct{})
	record := func(name string, ino int) {
		oracleMu.Lock()
		m := assigned[name]
		if m == nil {
			m = make(map[int]struct{})
			assigned[name] = m
		}
		m[ino] = struct{}{}
		oracleMu.Unlock()
	}
	legal := func(name string, ino int) bool {
		oracleMu.Lock()
		defer oracleMu.Unlock()
		m := assigned[name]
		_, ok := m[ino]
		return ok
	}
	for i := 0; i < names; i++ {
		record(nameOf(i), 1000+i)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var badReads, unexpectedWriteErr, readCount, notFoundCount, createCount, deleteCount atomic.Int64
	var inoSeq atomic.Int64
	var latMu sync.Mutex
	var readerLats [][]time.Duration

	// 写者：一半 Create（唯一新节点号），一半 Delete；ErrExists/NotFound 是预期。
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(1000 + id)))
			for !stop.Load() {
				name := nameOf(rnd.Intn(names))
				if rnd.Intn(2) == 0 {
					ino := int(5_000_000 + inoSeq.Add(1))
					record(name, ino) // 先登记 admissible 集合，再进入目录临界区
					switch err := d.Create(name, ino); err {
					case nil:
						createCount.Add(1)
					case bigdir.ErrExists:
						// 同名存活，正常竞争结果；预登记的号不会被目录返回。
					default:
						unexpectedWriteErr.Add(1)
					}
				} else {
					switch err := d.Delete(name); err {
					case nil:
						deleteCount.Add(1)
					case model.ErrNotFound:
						// 名字已被删，正常竞争结果。
					default:
						unexpectedWriteErr.Add(1)
					}
				}
			}
		}(w)
	}

	// 读者：每次成功读到的节点号必须在 oracle 集合内；本地留存延迟样本。
	for rd := 0; rd < readers; rd++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(2000 + id)))
			var lats []time.Duration
			for !stop.Load() {
				name := nameOf(rnd.Intn(names))
				s := time.Now()
				v, err := d.Lookup(name)
				lat := time.Since(s)
				readCount.Add(1)
				if len(lats) < 20000 {
					lats = append(lats, lat)
				}
				if err == nil {
					if !legal(name, v) {
						badReads.Add(1)
					}
				} else if err == model.ErrNotFound {
					notFoundCount.Add(1)
				} else {
					badReads.Add(1)
				}
			}
			latMu.Lock()
			readerLats = append(readerLats, lats)
			latMu.Unlock()
		}(rd)
	}

	time.Sleep(duration)
	stop.Store(true)
	wg.Wait()
	elapsed := time.Since(start)

	var allLats []time.Duration
	for _, ls := range readerLats {
		allLats = append(allLats, ls...)
	}
	contendedP99 := percentile(sortedDurations(allLats), 0.99)

	// 静态阶段：清空后写入确定映射，16 个读者并发精确回读。
	for i := 0; i < names; i++ {
		_ = d.Delete(nameOf(i))
	}
	for i := 0; i < names; i++ {
		if err := d.Create(nameOf(i), 8000+i); err != nil {
			panic(err)
		}
	}
	const steadyReaders = 16
	const perReader = 3000
	var swg sync.WaitGroup
	var steadyBad atomic.Int64
	for rd := 0; rd < steadyReaders; rd++ {
		swg.Add(1)
		go func(id int) {
			defer swg.Done()
			rnd := rand.New(rand.NewSource(int64(3000 + id)))
			for k := 0; k < perReader; k++ {
				i := rnd.Intn(names)
				v, err := d.Lookup(nameOf(i))
				if err != nil || v != 8000+i {
					steadyBad.Add(1)
					return
				}
			}
		}(rd)
	}
	swg.Wait()

	r.add(Gate{
		Name:        "concurrent_reads_coherent",
		Requirement: "并发创建删除交错时，读到的节点号都属于该名字 Create 登记集合（无串名/错节点）",
		Threshold:   "bad_reads == 0",
		Measured:    float64(badReads.Load()),
		Unit:        "bad reads",
		Pass:        badReads.Load() == 0,
		Hard:        true,
		Detail:      fmt.Sprintf(" reads=%d notfound=%d creates=%d deletes=%d", readCount.Load(), notFoundCount.Load(), createCount.Load(), deleteCount.Load()),
	})
	r.add(Gate{
		Name:        "concurrent_write_errors_expected_only",
		Requirement: "除 ErrExists/ErrNotFound 这类竞争结果外不得有意外错误",
		Threshold:   "unexpected_errors == 0",
		Measured:    float64(unexpectedWriteErr.Load()),
		Unit:        "errors",
		Pass:        unexpectedWriteErr.Load() == 0,
		Hard:        true,
	})
	r.add(Gate{
		Name:        "concurrent_read_p99_under_2ms",
		Requirement: "写者持续创建删除时，读者 p99 仍不超过 2ms",
		Threshold:   "contended p99 <= 2000 us",
		Measured:    float64(contendedP99.Nanoseconds()) / 1000.0,
		Unit:        "us",
		Pass:        contendedP99 <= bigdir.LookupBudget,
		Hard:        true,
		Detail:      fmt.Sprintf("采样 %d 次读延迟", len(allLats)),
	})
	r.add(Gate{
		Name:        "steady_phase_exact_node_numbers",
		Requirement: "稳定映射下 16 读者并发回读 48000 次节点号全一致",
		Threshold:   "steady_bad == 0",
		Measured:    float64(steadyBad.Load()),
		Unit:        "bad reads",
		Pass:        steadyBad.Load() == 0,
		Hard:        true,
	})
	r.add(Gate{
		Name:        "coherence_duration_completed",
		Requirement: "并发阶段按配置时长跑完（≥90%）",
		Threshold:   fmt.Sprintf("elapsed >= %.0fs", duration.Seconds()*0.9),
		Measured:    elapsed.Seconds(),
		Unit:        "s",
		Pass:        elapsed >= time.Duration(float64(duration)*0.9),
		Hard:        true,
	})

	r.finalize(elapsed)
	return r
}
