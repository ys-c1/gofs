package scrubsched

import (
	"fmt"
	"sort"
	"sync"
	"testing"
)

const (
	totalBlocks = 200000 // 200GB / 1MB
	bwMBs       = 600    // 盘带宽 600MB/s
	threeHours  = 3 * 3600 * 1000
)

func percentile(lat []float64, q float64) float64 {
	cp := append([]float64(nil), lat...)
	sort.Float64s(cp)
	return cp[int(q*float64(len(cp)-1))]
}

// 写内容并返回原始副本，便于迁移后比对。
func writeBlocks(t *testing.T, d *Disk, ids []int) map[int][]byte {
	t.Helper()
	orig := map[int][]byte{}
	for _, id := range ids {
		data := []byte(fmt.Sprintf("block-%08d", id))
		if err := d.Write(id, data); err != nil {
			t.Fatalf("写块 %d 失败：%v", id, err)
		}
		orig[id] = data
	}
	return orig
}

// 需求：在线 p99 ≤ 12ms、坏块迁移率 100%、巡检 ≤ 3 小时、迁移后内容一致。
func TestScrubSLA(t *testing.T) {
	d := NewDisk(totalBlocks, 16)
	bad := []int{0, 3, 4, 7, 8, 31, 32, totalBlocks - 1} // 含片边界的 8 个坏块
	orig := writeBlocks(t, d, bad)
	for _, b := range bad {
		d.InjectBad(b)
	}

	m := &Metrics{}
	s, err := NewScrubber(d, NewSched(bwMBs), m, 4, 0.05)
	if err != nil {
		t.Fatalf("建巡检器失败：%v", err)
	}
	elapsed := s.Run()

	if elapsed > threeHours {
		t.Fatalf("巡检耗时 %.0fms 超过 3 小时", elapsed)
	}
	lat := s.Latencies()
	if len(lat) == 0 {
		t.Fatal("没有在线读样本")
	}
	if p99 := percentile(lat, 0.99); p99 > 12 {
		t.Fatalf("在线读 p99=%.2fms 超过 12ms", p99)
	}
	_, found, migrated := m.Snapshot()
	if found != len(bad) || migrated != len(bad) {
		t.Fatalf("坏块迁移率不是 100%%：发现 %d 迁移 %d", found, migrated)
	}
	if p := d.Pending(); p != 0 {
		t.Fatalf("还有 %d 个坏块未迁移", p)
	}
	for _, b := range bad {
		got, err := d.Read(b)
		if err != nil {
			t.Fatalf("迁移后读坏块 %d 报错：%v", b, err)
		}
		if string(got) != string(orig[b]) {
			t.Fatalf("块 %d 迁移后内容不一致：%q != %q", b, got, orig[b])
		}
	}
}

// 对照：大片高占空比（事故配置）会把在线 p99 打爆。
func TestNaiveScrubBlowsUp(t *testing.T) {
	d := NewDisk(totalBlocks, 16)
	m := &Metrics{}
	s, err := NewScrubber(d, NewSched(bwMBs), m, 128, 0.9)
	if err != nil {
		t.Fatalf("建巡检器失败：%v", err)
	}
	s.Run()
	if p99 := percentile(s.Latencies(), 0.99); p99 <= 150 {
		t.Fatalf("事故配置 p99 应远超 150ms，实际 %.2fms", p99)
	}
}

// 需求：坏块边界附近长期巡检不异常——邻块不误报、不重映射、内容不变，
// 已退役块多轮巡检不重复计数。
func TestBoundaryLongRun(t *testing.T) {
	const blocks = 64
	d := NewDisk(blocks, 16)
	bad := []int{0, 3, 4, 7, 8, 31, 32, blocks - 1} // 片边界与盘首尾
	isBad := map[int]bool{}
	for _, b := range bad {
		isBad[b] = true
	}
	all := make([]int, 0, blocks)
	for i := 0; i < blocks; i++ {
		all = append(all, i)
	}
	orig := writeBlocks(t, d, all)
	for _, b := range bad {
		d.InjectBad(b)
	}

	m := &Metrics{}
	s, err := NewScrubber(d, NewSched(bwMBs), m, 4, 0.05)
	if err != nil {
		t.Fatalf("建巡检器失败：%v", err)
	}
	for round := 0; round < 50; round++ {
		s.Run()
	}

	_, found, migrated := m.Snapshot()
	if found != len(bad) || migrated != len(bad) {
		t.Fatalf("长期巡检后计数异常：发现 %d 迁移 %d，应都是 %d", found, migrated, len(bad))
	}
	if p := d.Pending(); p != 0 {
		t.Fatalf("还有 %d 个坏块未迁移", p)
	}
	for _, i := range all {
		if !isBad[i] && d.Remapped(i) {
			t.Fatalf("坏块邻块 %d 被误迁移", i)
		}
		got, err := d.Read(i)
		if err != nil {
			t.Fatalf("长期巡检后读块 %d 报错：%v", i, err)
		}
		if string(got) != string(orig[i]) {
			t.Fatalf("长期巡检后块 %d 内容被改：%q != %q", i, got, orig[i])
		}
	}
}

// 需求：并发读写时观测到的坏块计数与迁移数一致。
func TestConcurrentCounters(t *testing.T) {
	const blocks = 2000
	d := NewDisk(blocks, 16)
	bad := []int{10, 100, 250, 501, 999, 1000, 1500, 1999}
	all := make([]int, 0, blocks)
	for i := 0; i < blocks; i++ {
		all = append(all, i)
	}
	writeBlocks(t, d, all)
	for _, b := range bad {
		d.InjectBad(b)
	}

	m := &Metrics{}
	s, err := NewScrubber(d, NewSched(bwMBs), m, 4, 0.5)
	if err != nil {
		t.Fatalf("建巡检器失败：%v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// 并发写
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = d.Write(i%blocks, []byte(fmt.Sprintf("w-%d", i)))
		}
	}()
	// 并发读
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = d.Read(i % blocks)
		}
	}()
	// 并发观测：坏块计数与迁移计数必须始终一致
	obsErr := make(chan string, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, found, migrated := m.Snapshot()
			if found != migrated {
				select {
				case obsErr <- fmt.Sprintf("观测到计数不一致：发现 %d 迁移 %d", found, migrated):
				default:
				}
				return
			}
		}
	}()

	s.Run()
	close(stop)
	wg.Wait()

	select {
	case msg := <-obsErr:
		t.Fatal(msg)
	default:
	}
	_, found, migrated := m.Snapshot()
	if found != len(bad) || migrated != len(bad) {
		t.Fatalf("并发下迁移率不是 100%%：发现 %d 迁移 %d", found, migrated)
	}
	if p := d.Pending(); p != 0 {
		t.Fatalf("并发下还有 %d 个坏块未迁移", p)
	}
}

func TestNewScrubberBadOption(t *testing.T) {
	d := NewDisk(8, 1)
	m := &Metrics{}
	if _, err := NewScrubber(d, NewSched(bwMBs), m, 0, 0.5); err == nil {
		t.Fatal("chunk 为 0 应报错")
	}
	if _, err := NewScrubber(d, NewSched(bwMBs), m, 4, 1.5); err == nil {
		t.Fatal("占空比超过 1 应报错")
	}
}
