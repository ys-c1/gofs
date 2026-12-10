package dir

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"gofs/internal/model"
)

// TestConcurrentCreateUnlinkAccounting 并发建删交错后，扁平表计数与
// 实际快照严格对账；同名并发创建恰有一个赢家。
func TestConcurrentCreateUnlinkAccounting(t *testing.T) {
	d := New()
	const workers, per = 32, 500
	var createOK, unlinkOK atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < per; i++ {
				p := fmt.Sprintf("/d-%d-%d", w, i)
				if err := d.Create(p, w*per+i+1); err != nil {
					t.Errorf("Create %s: %v", p, err)
					return
				}
				createOK.Add(1)
				if err := d.Unlink(p); err != nil {
					t.Errorf("Unlink %s: %v", p, err)
					return
				}
				unlinkOK.Add(1)
			}
			// 同一名字反复建删。
			same := fmt.Sprintf("/same-%d", w)
			if err := d.Create(same, 9000+w); err == nil {
				createOK.Add(1)
				if err := d.Unlink(same); err != nil {
					t.Errorf("Unlink same: %v", err)
				} else {
					unlinkOK.Add(1)
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if createOK.Load() != unlinkOK.Load() {
		t.Fatalf("建删计数不平衡 create=%d unlink=%d", createOK.Load(), unlinkOK.Load())
	}
	if d.Len() != 1 || d.Count() != 0 { // 只剩根 "/"
		t.Fatalf("收尾应只剩根：Len=%d Count=%d", d.Len(), d.Count())
	}
	if snap := d.Snapshot(); len(snap) != 1 || snap[0].Path != "/" {
		t.Fatalf("快照异常：%+v", snap)
	}
}

// TestConcurrentSameNameOneWinner 多 goroutine 同名 Create 只有一个成功，
// 且之后该名字可被 Lookup 到赢家 inode；Unlink 后名字消失。
func TestConcurrentSameNameOneWinner(t *testing.T) {
	d := New()
	const g = 128
	start := make(chan struct{})
	var ok, fail atomic.Int64
	var winnerIno atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			err := d.Create("/race-name", 1000+i)
			if err == nil {
				ok.Add(1)
				winnerIno.Store(int64(1000 + i))
			} else if err == model.ErrExist {
				fail.Add(1)
			} else {
				t.Errorf("意外错误：%v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || fail.Load() != g-1 {
		t.Fatalf("同名竞争：ok=%d exist=%d（期望 1/%d）", ok.Load(), fail.Load(), g-1)
	}
	got, err := d.Lookup("/race-name")
	if err != nil || int64(got) != winnerIno.Load() {
		t.Fatalf("赢家 inode 解析错误：got=%d err=%v winner=%d", got, err, winnerIno.Load())
	}
	if err := d.Unlink("/race-name"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Lookup("/race-name"); err != model.ErrNotFound {
		t.Fatalf("删除后应 NotFound：%v", err)
	}
}

// TestCreateParentAndValidation 新增 Create 的父目录校验与参数校验。
func TestCreateParentAndValidation(t *testing.T) {
	d := New()
	if err := d.Create("/a/b", 1); err != model.ErrNotFound {
		t.Fatalf("父目录缺失应 NotFound：%v", err)
	}
	if err := d.Create("/a", 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Create("/a", 2); err != model.ErrExist {
		t.Fatalf("重复 Create 应 ErrExist：%v", err)
	}
	if err := d.Link("/a", 2); err != nil { // Link 保留覆盖语义
		t.Fatal(err)
	}
	if id, _ := d.Lookup("/a"); id != 2 {
		t.Fatalf("Link 覆盖后 inode 应为 2，实得 %d", id)
	}
	for _, p := range []string{"", "relative", "/"} {
		if err := d.Create(p, 1); err != model.ErrBadOption {
			t.Fatalf("路径 %q 应 BadOption：%v", p, err)
		}
	}
	if err := d.Unlink("/"); err != model.ErrBadOption {
		t.Fatalf("删除根应 BadOption：%v", err)
	}
	if err := d.Unlink("/missing"); err != model.ErrNotFound {
		t.Fatalf("删除缺失应 NotFound：%v", err)
	}
}
