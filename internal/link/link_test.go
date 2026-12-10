package link

import (
	"sync"
	"testing"

	"gofs/internal/model"
)

// TestConcurrentNoLostUpdate 并发增减链接，计数不能少。修复前裸 map 上有
// 数据竞争，40 次并行增减会丢掉部分更新。
func TestConcurrentNoLostUpdate(t *testing.T) {
	tb := New()
	if err := tb.Create(1); err != nil {
		t.Fatal(err)
	}
	const workers = 8
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_ = tb.Link(1)
			}
		}()
	}
	wg.Wait()
	if got := tb.Count(1); got != 1+workers*100 {
		t.Fatalf("并发后计数应为 %d，实为 %d", 1+workers*100, got)
	}
}

func TestLinkUnlink(t *testing.T) {
	tb := New()
	if err := tb.Create(1); err != nil {
		t.Fatal(err)
	}
	_ = tb.Link(1)
	_ = tb.Link(1)
	if tb.Count(1) != 3 {
		t.Fatalf("计数不对：%d", tb.Count(1))
	}
	for i := 0; i < 2; i++ {
		if free, err := tb.Unlink(1); err != nil || free {
			t.Fatalf("不应回收：%v %v", free, err)
		}
	}
	if free, err := tb.Unlink(1); err != nil || !free {
		t.Fatalf("应回收：%v %v", free, err)
	}
	if _, err := tb.Unlink(1); err != model.ErrNotFound {
		t.Fatal("已回收应报错")
	}
}
