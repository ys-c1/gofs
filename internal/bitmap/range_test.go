package bitmap

import (
	"math/rand"
	"sync"
	"testing"

	"gofs/internal/model"
)

// TestSetClearRange 覆盖区间置位/清位的返回值语义与边界。
func TestSetClearRange(t *testing.T) {
	b := New(200)
	changed, err := b.SetRange(0, 200)
	if err != nil || changed != 200 || b.Used() != 200 {
		t.Fatalf("全量置位不对：%d %v used=%d", changed, err, b.Used())
	}
	changed, err = b.SetRange(0, 200)
	if err != nil || changed != 0 {
		t.Fatalf("重复置位应返回 0：%d %v", changed, err)
	}
	changed, err = b.ClearRange(5, 100)
	if err != nil || changed != 100 || b.Used() != 100 {
		t.Fatalf("清位不对：%d %v used=%d", changed, err, b.Used())
	}
	changed, err = b.ClearRange(5, 100)
	if err != nil || changed != 0 {
		t.Fatalf("重复清位应返回 0：%d %v", changed, err)
	}
	// 跨越字边界的非对齐区间。
	b2 := New(300)
	if n, _ := b2.SetRange(13, 250); n != 250 || b2.Used() != 250 {
		t.Fatalf("非对齐置位不对：%d used=%d", n, b2.Used())
	}
	if n, _ := b2.ClearRange(13, 250); n != 250 || b2.Used() != 0 {
		t.Fatalf("非对齐清位不对：%d used=%d", n, b2.Used())
	}
	// 非法区间。
	if _, err := b.SetRange(-1, 4); err != model.ErrBadOption {
		t.Fatal("负起点应报错")
	}
	if _, err := b.SetRange(199, 2); err != model.ErrBadOption {
		t.Fatal("越界应报错")
	}
	if _, err := b.SetRange(0, 0); err != model.ErrBadOption {
		t.Fatal("零长应报错")
	}
	if b.Size() != 200 {
		t.Fatalf("Size 不对：%d", b.Size())
	}
}

// TestRangeConcurrent 并发置清不重叠区间时计数必须精确。
// Bitmap 本身不加锁（单块位操作由调用方串行化），这里用互斥锁包住区间
// 调用，验证区间批量码在“按区间串行、区间内部字操作”下计数正确。
func TestRangeConcurrent(t *testing.T) {
	const n = 1 << 16
	b := New(n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	const workers = 16
	chunk := n / workers
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			start := w * chunk
			mu.Lock()
			got, err := b.SetRange(start, chunk)
			mu.Unlock()
			if err != nil || got != chunk {
				t.Errorf("worker %d 置位不对：%d %v", w, got, err)
			}
		}(w)
	}
	wg.Wait()
	if b.Used() != n {
		t.Fatalf("并发置位后已用应为 %d：%d", n, b.Used())
	}
	// 随机顺序并发回收，最终必须归零，计数不得为负。
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			start := w * chunk
			mu.Lock()
			got, err := b.ClearRange(start, chunk)
			mu.Unlock()
			if err != nil || got != chunk {
				t.Errorf("worker %d 清位不对：%d %v", w, got, err)
			}
		}(w)
	}
	wg.Wait()
	if b.Used() != 0 {
		t.Fatalf("并发清位后已用应为 0：%d", b.Used())
	}
}

// TestRandomRangeMatchesNaive 用朴素位数组对拍区间操作，确认批量码正确。
func TestRandomRangeMatchesNaive(t *testing.T) {
	const n = 1000
	rng := rand.New(rand.NewSource(7))
	got := New(n)
	want := make([]bool, n)
	usedWant := 0
	for iter := 0; iter < 2000; iter++ {
		start := rng.Intn(n)
		length := rng.Intn(n-start) + 1
		if rng.Intn(2) == 0 {
			changed, err := got.SetRange(start, length)
			if err != nil {
				t.Fatal(err)
			}
			naive := 0
			for i := start; i < start+length; i++ {
				if !want[i] {
					want[i] = true
					naive++
				}
			}
			usedWant += naive
			if changed != naive {
				t.Fatalf("SetRange 返回 %d，朴素应 %d", changed, naive)
			}
		} else {
			changed, err := got.ClearRange(start, length)
			if err != nil {
				t.Fatal(err)
			}
			naive := 0
			for i := start; i < start+length; i++ {
				if want[i] {
					want[i] = false
					naive++
				}
			}
			usedWant -= naive
			if changed != naive {
				t.Fatalf("ClearRange 返回 %d，朴素应 %d", changed, naive)
			}
		}
		if got.Used() != usedWant {
			t.Fatalf("第 %d 轮已用漂移：%d != %d", iter, got.Used(), usedWant)
		}
	}
}
