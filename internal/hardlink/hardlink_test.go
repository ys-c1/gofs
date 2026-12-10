package hardlink

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// TestFortyLinksShareBlocksAndReclaim 还原问题场景：12000 个可用块、一个
// 30 块的文件、40 个硬链接。链接不应重复分配块，删掉 39 个后仍有 11970
// 可用，删掉最后一个后 5 秒内回到 12000。
func TestFortyLinksShareBlocksAndReclaim(t *testing.T) {
	const (
		total  = 12000
		blocks = 30
	)
	m := New(total)
	if err := m.Create(7, blocks, "f0"); err != nil {
		t.Fatal(err)
	}
	if got := m.Free(); got != total-blocks {
		t.Fatalf("建文件后可用块应为 %d，实为 %d", total-blocks, got)
	}
	for i := 1; i < MaxLinks; i++ {
		if err := m.Link(7, fmt.Sprintf("f%d", i)); err != nil {
			t.Fatalf("第 %d 个链接失败：%v", i, err)
		}
	}
	if got := m.Count(7); got != MaxLinks {
		t.Fatalf("链接数应为 %d，实为 %d", MaxLinks, got)
	}
	if got := m.Blocks(7); got != blocks {
		t.Fatalf("共享块数应仍为 %d，实为 %d", blocks, got)
	}
	if got := m.Free(); got != total-blocks {
		t.Fatalf("加链接不应占块，可用块应为 %d，实为 %d", total-blocks, got)
	}

	// 删掉 39 个。
	for i := 1; i < MaxLinks; i++ {
		freed, err := m.Unlink(7, fmt.Sprintf("f%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if freed {
			t.Fatalf("删掉第 %d 个链接时不应回收", i)
		}
	}
	if got := m.Free(); got != total-blocks {
		t.Fatalf("删 39 个后可用块应仍为 %d，实为 %d", total-blocks, got)
	}
	if got := m.Count(7); got != 1 {
		t.Fatalf("应剩 1 个链接，实为 %d", got)
	}

	// 删掉最后一个，必须在 5 秒内回收。
	start := time.Now()
	freed, err := m.Unlink(7, "f0")
	if err != nil || !freed {
		t.Fatalf("最后一个链接应触发回收：%v %v", freed, err)
	}
	if got := m.Free(); got != total {
		t.Fatalf("回收后可用块应为 %d，实为 %d", total, got)
	}
	if d := time.Since(start); d > ReclaimDeadline {
		t.Fatalf("回收耗时 %v，超过 %v", d, ReclaimDeadline)
	}
	if err := m.Audit(); err != nil {
		t.Fatalf("回收后一致性校验失败：%v", err)
	}
}

// TestCountAlwaysMatchesNames 并发链接与删除，最终计数等于名字集合大小。
func TestCountAlwaysMatchesNames(t *testing.T) {
	m := New(1000)
	if err := m.Create(1, 10, "base"); err != nil {
		t.Fatal(err)
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				name := fmt.Sprintf("w%d-%d", w, i)
				start := time.Now()
				if err := m.Link(1, name); err != nil && !errors.Is(err, ErrLinkLimit) {
					errs <- err
					return
				}
				if d := time.Since(start); d > 20*time.Millisecond {
					errs <- fmt.Errorf("Link 耗时 %v 超过 20ms", d)
					return
				}
				start = time.Now()
				if _, err := m.Unlink(1, name); err != nil && !errors.Is(err, model.ErrNotFound) {
					errs <- err
					return
				}
				if d := time.Since(start); d > 20*time.Millisecond {
					errs <- fmt.Errorf("Unlink 耗时 %v 超过 20ms", d)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got, want := m.Count(1), len(m.Names(1)); got != want {
		t.Fatalf("并发后计数 %d 与名字数 %d 漂移", got, want)
	}
	if got := m.Count(1); got != 1 {
		t.Fatalf("并发增删各 200 次后应回到 1，实为 %d", got)
	}
	if err := m.Audit(); err != nil {
		t.Fatalf("并发后一致性校验失败：%v", err)
	}
}

// TestLinkLimitBoundaryLongRun 在 40 这一边界上反复运行，不越界、不损坏。
func TestLinkLimitBoundaryLongRun(t *testing.T) {
	m := New(1000)
	if err := m.Create(2, 5, "base"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for round := 0; time.Now().Before(deadline) || round < 100; round++ {
		for i := 1; i < MaxLinks; i++ {
			if err := m.Link(2, fmt.Sprintf("n%d", i)); err != nil {
				t.Fatalf("第 %d 轮第 %d 个链接失败：%v", round, i, err)
			}
		}
		if got := m.Count(2); got != MaxLinks {
			t.Fatalf("第 %d 轮链接数应为 %d，实为 %d", round, MaxLinks, got)
		}
		if err := m.Link(2, "overflow"); !errors.Is(err, ErrLinkLimit) {
			t.Fatalf("第 %d 轮第 41 个链接应被拒绝，实为 %v", round, err)
		}
		names := m.Names(2)
		if len(names) != MaxLinks {
			t.Fatalf("第 %d 轮名字数应为 %d，实为 %d", round, MaxLinks, len(names))
		}
		have := map[string]bool{}
		for _, n := range names {
			have[n] = true
		}
		if !have["base"] {
			t.Fatalf("第 %d 轮首个名字 base 丢失：%v", round, names)
		}
		for i := 1; i < MaxLinks; i++ {
			if !have[fmt.Sprintf("n%d", i)] {
				t.Fatalf("第 %d 轮名字 n%d 丢失：%v", round, i, names)
			}
		}
		for i := 1; i < MaxLinks; i++ {
			if _, err := m.Unlink(2, fmt.Sprintf("n%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		if got := m.Count(2); got != 1 {
			t.Fatalf("第 %d 轮清理后应剩 1，实为 %d", round, got)
		}
	}
	if err := m.Audit(); err != nil {
		t.Fatalf("边界长跑后一致性校验失败：%v", err)
	}
	if got := m.Free(); got != 995 {
		t.Fatalf("长跑后可用块应回到 995，实为 %d", got)
	}
}

// TestCreateRejectsOverAllocation 防止一次分配超过可用块。
func TestCreateRejectsOverAllocation(t *testing.T) {
	m := New(10)
	if err := m.Create(1, 11, "big"); err != model.ErrNoSpace {
		t.Fatalf("超额分配应报错：%v", err)
	}
	if err := m.Create(2, 10, "exact"); err != nil {
		t.Fatal(err)
	}
	if got := m.Free(); got != 0 {
		t.Fatalf("用尽后可用块应为 0，实为 %d", got)
	}
}
