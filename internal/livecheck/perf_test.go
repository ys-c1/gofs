package livecheck

import (
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"
)

// seqRead 是“全量顺序读”基线：按分片顺序读出全部 inode 与目录项记录，
// 不做任何比对。检查耗时不得超过它的 1.5 倍。
func (s *Store) seqRead() int {
	n := 0
	s.scanInodes(func(inodeRec) { n++ })
	s.scanEntries(func(entryRec) { n++ })
	return n
}

func populate(s *Store, files int) {
	for i := 0; i < files; i++ {
		_ = s.CreateFile(i, fmt.Sprintf("/f%06d", i))
	}
}

func ratioOf(check, base time.Duration) float64 {
	if base <= 0 {
		return 0
	}
	return float64(check) / float64(base)
}

// TestCheckCostVsSequentialRead 要求检查耗时不超过全盘顺序读的 1.5 倍。
func TestCheckCostVsSequentialRead(t *testing.T) {
	s := New()
	populate(s, 200000)

	// 预热，避免首次扩容的分配计入基线。
	_ = s.seqRead()
	_ = s.Check()

	base := time.Duration(0)
	for i := 0; i < 3; i++ {
		start := time.Now()
		_ = s.seqRead()
		base += time.Since(start)
	}
	base /= 3

	check := time.Duration(0)
	for i := 0; i < 3; i++ {
		start := time.Now()
		_ = s.Check()
		check += time.Since(start)
	}
	check /= 3

	if r := ratioOf(check, base); r > 1.5 {
		t.Fatalf("检查耗时是全量顺序读的 %.2f 倍，超过 1.5 倍（check=%v base=%v）", r, check, base)
	} else {
		t.Logf("检查耗时是全量顺序读的 %.2f 倍（check=%v base=%v）", r, check, base)
	}
}

// TestWriteP99UnderCheck 在检查持续运行时统计写入延迟，p99 必须低于 10ms。
func TestWriteP99UnderCheck(t *testing.T) {
	s := New()
	populate(s, 20000)

	stop := make(chan struct{})
	done := make(chan struct{})

	// 后台不停做检查，制造与写入的竞争。
	var checkerWg sync.WaitGroup
	for k := 0; k < 2; k++ {
		checkerWg.Add(1)
		go func() {
			defer checkerWg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = s.Check()
				}
			}
		}()
	}

	const writers = 8
	const perWriter = 5000
	lat := make([]time.Duration, 0, writers*perWriter)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, perWriter)
			base := 20000 + w*1000
			for i := 0; i < perWriter; i++ {
				id := base + i%500
				a := fmt.Sprintf("/w%d/a%03d", w, i%500)
				b := fmt.Sprintf("/w%d/b%03d", w, i%500)
				start := time.Now()
				_ = s.CreateFile(id, a)
				_ = s.Rename(a, b)
				_ = s.Unlink(b, 0)
				local = append(local, time.Since(start))
			}
			mu.Lock()
			lat = append(lat, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	close(stop)
	checkerWg.Wait()
	close(done)

	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p99 := lat[len(lat)*99/100]
	if p99 > 10*time.Millisecond {
		t.Fatalf("写入 p99=%v 超过 10ms", p99)
	}
	if p99 > 0 {
		t.Logf("写入 p99=%v，样本 %d", p99, len(lat))
	}
}

// TestNoMissedFaults 随机注入故障，检查必须全部报出（漏报为零）。
func TestNoMissedFaults(t *testing.T) {
	const rounds = 40
	missed := 0
	for r := 0; r < rounds; r++ {
		s := New()
		populate(s, 200)
		wantLeak := map[int]bool{}
		wantLost := map[int]bool{}
		wantOrphan := map[int]bool{}
		wantDangle := map[string]bool{}

		// 每轮注入 8 处故障，位置由轮次决定，覆盖各类。
		for k := 0; k < 8; k++ {
			id := (r*31 + k*17) % 200
			switch k % 4 {
			case 0:
				if err := s.InjectLeak(id); err == nil {
					wantLeak[id] = true
				}
			case 1:
				if err := s.InjectLostRef(id); err == nil {
					wantLost[id] = true
				}
			case 2:
				if err := s.InjectOrphan(id); err == nil {
					wantOrphan[id] = true
				}
			case 3:
				p := fmt.Sprintf("/dangling-%d-%d", r, k)
				if err := s.InjectDangling(p, 900000+r*10+k); err == nil {
					wantDangle[p] = true
				}
			}
		}
		rep := s.Check()

		// 同一 inode 多类故障时结果互斥：孤儿优先，不会同时出现在泄漏/丢失里。
		for id := range wantLeak {
			if wantOrphan[id] {
				continue
			}
			if !containsInt(rep.Leaked, id) {
				missed++
				t.Errorf("第 %d 轮漏报泄漏 inode %d", r, id)
			}
		}
		for id := range wantLost {
			if wantOrphan[id] {
				continue
			}
			if !containsInt(rep.Lost, id) {
				missed++
				t.Errorf("第 %d 轮漏报丢引用 inode %d", r, id)
			}
		}
		for id := range wantOrphan {
			if !containsInt(rep.Orphans, id) {
				missed++
				t.Errorf("第 %d 轮漏报孤儿 inode %d", r, id)
			}
		}
		for p := range wantDangle {
			if !containsString(rep.Dangling, p) {
				missed++
				t.Errorf("第 %d 轮漏报悬空项 %s", r, p)
			}
		}
	}
	if missed != 0 {
		t.Fatalf("共漏报 %d 处", missed)
	}
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func containsString(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
