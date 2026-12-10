package livecheck

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// buildHealthy 造一个 n 个文件的健康文件系统。
func buildHealthy(s *Store, n int) {
	for i := 0; i < n; i++ {
		_ = s.CreateFile(i, fmt.Sprintf("/f%03d", i))
	}
}

func TestCheckHealthy(t *testing.T) {
	s := New()
	buildHealthy(s, 100)
	r := s.Check()
	if r.Findings() != 0 {
		t.Fatalf("健康文件系统不应有不一致：%+v", r)
	}
	if r.ScannedInodes != 100 || r.ScannedEntries != 100 {
		t.Fatalf("扫描不完整：%d %d", r.ScannedInodes, r.ScannedEntries)
	}
}

func TestDetectInjectedFaults(t *testing.T) {
	s := New()
	buildHealthy(s, 20)
	// inode 0 泄漏，inode 1 丢引用，inode 5 成孤儿，/f007 悬空到 999。
	if err := s.InjectLeak(0); err != nil {
		t.Fatal(err)
	}
	if err := s.InjectLostRef(1); err != nil {
		t.Fatal(err)
	}
	if err := s.InjectOrphan(5); err != nil {
		t.Fatal(err)
	}
	if err := s.InjectDangling("/f007", 999); err != nil {
		t.Fatal(err)
	}
	// /f007 原记录被覆盖，原 inode 7 的目录项计数也随之减少。
	r := s.Check()
	if !equalInts(r.Leaked, []int{0}) {
		t.Fatalf("泄漏应只报 0：%v", r.Leaked)
	}
	if !equalInts(r.Lost, []int{1}) {
		t.Fatalf("丢引用应只报 1：%v", r.Lost)
	}
	if !equalInts(r.Orphans, []int{5, 7}) {
		// 7 的目录项被悬空项覆盖后本身没有任何引用，属真实不一致。
		t.Fatalf("孤儿不对：%v", r.Orphans)
	}
	if !equalStrings(r.Dangling, []string{"/f007"}) {
		t.Fatalf("悬空不对：%v", r.Dangling)
	}
}

// TestNoFalsePositivesUnderWrites 在持续写入中反复检查，误报必须为零。
func TestNoFalsePositivesUnderWrites(t *testing.T) {
	s := New()
	buildHealthy(s, 2000)

	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			base := 2000 + w*100
			for i := 0; !stop.Load(); i++ {
				id := base + i%100
				a := fmt.Sprintf("/w%d/f%03d", w, i%100)
				b := fmt.Sprintf("/w%d/g%03d", w, i%100)
				_ = s.CreateFile(id, a)
				_ = s.Rename(a, b)
				_ = s.Unlink(b, 0)
			}
		}(w)
	}

	checks := 0
	for checks < 200 {
		r := s.Check()
		if n := r.Findings(); n != 0 {
			t.Errorf("并发写入下出现误报 %d 处：%+v", n, r)
			break
		}
		checks++
	}
	stop.Store(true)
	wg.Wait()
	if r := s.Check(); r.Findings() != 0 {
		t.Fatalf("收敛后仍有不一致：%+v", r)
	}
}

// TestConcurrentChecksAgree 多检查器并发运行，结果必须一致。
func TestConcurrentChecksAgree(t *testing.T) {
	s := New()
	buildHealthy(s, 1000)
	_ = s.InjectLeak(3)
	_ = s.InjectDangling("/gone", 12345)

	// 后台持续写，模拟检查期间写入不停止。
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			id := 1000 + i%50
			p := fmt.Sprintf("/c%02d", i%50)
			_ = s.CreateFile(id, p)
			_ = s.Unlink(p, 0)
		}
	}()

	var wgChecks sync.WaitGroup
	var mu sync.Mutex
	var first *Report
	for k := 0; k < 8; k++ {
		wgChecks.Add(1)
		go func() {
			defer wgChecks.Done()
			for i := 0; i < 20; i++ {
				r := s.Check()
				// 并发写的是 1000+ 号段且总是成对出现，不应进入报告。
				if !equalInts(r.Leaked, []int{3}) || !equalStrings(r.Dangling, []string{"/gone"}) {
					t.Errorf("并发检查结果不一致：%+v", r)
					return
				}
				mu.Lock()
				if first == nil {
					cp := r
					first = &cp
				} else if !first.Equal(r) {
					t.Errorf("两次检查不一致：%+v vs %+v", *first, r)
				}
				mu.Unlock()
			}
		}()
	}
	wgChecks.Wait()
	stop.Store(true)
	wg.Wait()
}

// TestLongRunNoDrift 长期反复增删后，检查结果应保持稳定为空。
func TestLongRunNoDrift(t *testing.T) {
	s := New()
	const files = 500
	buildHealthy(s, files)

	for round := 0; round < 20; round++ {
		for i := 0; i < files; i++ {
			p := fmt.Sprintf("/f%03d", i)
			_ = s.Rename(p, p+".tmp")
			_ = s.Rename(p+".tmp", p)
		}
		if r := s.Check(); r.Findings() != 0 {
			t.Fatalf("第 %d 轮出现漂移：%+v", round, r)
		}
	}
	if got := s.Gen(); got != uint64(20*files*2+files) {
		t.Fatalf("事务计数不对：%d", got)
	}
}
