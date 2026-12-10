package mount

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

func mounted(t *testing.T) *State {
	t.Helper()
	s := &State{}
	if err := s.Mount(Options{UID: 0}); err != nil {
		t.Fatal(err)
	}
	return s
}

// 事故复现：300 个未完成写时切只读必须失败，之后写入不能反而失败。
func TestRemountRejectsWithPendingWrites(t *testing.T) {
	s := mounted(t)
	const writers = 300
	leases := make([]*Lease, 0, writers)
	for i := 0; i < writers; i++ {
		l, err := s.AcquireWrite()
		if err != nil {
			t.Fatalf("受理第 %d 个写失败：%v", i, err)
		}
		leases = append(leases, l)
	}
	if s.Pending() != writers {
		t.Fatalf("未完成写应为 %d：%d", writers, s.Pending())
	}
	if err := s.Remount(Options{ReadOnly: true, UID: 0}); !errors.Is(err, model.ErrInUse) {
		t.Fatalf("有未完成写不应切只读，得到 %v", err)
	}
	if s.Options().ReadOnly {
		t.Fatal("切换被拒后不应变成只读")
	}
	// 被拒之后，后续 120 条写必须全部成功。
	for i := 0; i < 120; i++ {
		if err := s.Write(func() error { return nil }); err != nil {
			t.Fatalf("切换被拒后第 %d 条写失败：%v", i, err)
		}
	}
	for _, l := range leases {
		l.End()
	}
	if s.Pending() != 0 {
		t.Fatalf("写完应收敛为 0：%d", s.Pending())
	}
	if err := s.SwitchReadOnly(time.Second); err != nil {
		t.Fatalf("清空后应能切只读：%v", err)
	}
}

// 错误可区分：切只读被拒是 ErrInUse，真正只读上的写是 ErrReadOnly。
func TestErrorsAreDistinguishable(t *testing.T) {
	s := mounted(t)
	l, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	swErr := s.SwitchReadOnly(0)
	if !errors.Is(swErr, model.ErrInUse) || errors.Is(swErr, model.ErrReadOnly) {
		t.Fatalf("有未完成写应返回 ErrInUse：%v", swErr)
	}
	l.End()
	if err := s.SwitchReadOnly(time.Second); err != nil {
		t.Fatal(err)
	}
	woErr := s.Write(func() error { t.Fatal("只读时不应执行写"); return nil })
	if !errors.Is(woErr, model.ErrReadOnly) || errors.Is(woErr, model.ErrInUse) {
		t.Fatalf("只读上的写应返回 ErrReadOnly：%v", woErr)
	}
	if _, err := s.AcquireWrite(); !errors.Is(err, model.ErrReadOnly) {
		t.Fatalf("只读上的申请写许可应返回 ErrReadOnly：%v", err)
	}
}

// 切换超过 1 秒必须被截断，且超时后保持可写、等待中的写不受影响。
func TestSwitchBoundedToOneSecond(t *testing.T) {
	s := mounted(t)
	l, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.SwitchReadOnly(5 * time.Second) // 应被截断到 1 秒
	elapsed := time.Since(start)
	if !errors.Is(err, model.ErrInUse) {
		t.Fatalf("超时仍应返回 ErrInUse：%v", err)
	}
	if elapsed < 900*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("超时应被截断到约 1 秒，实际 %v", elapsed)
	}
	if s.Options().ReadOnly {
		t.Fatal("超时不应变成只读")
	}
	// 切换超时不会让持有者丢失写许可；它之后仍能正常结束。
	l.End()
	if s.Pending() != 0 {
		t.Fatalf("结束应清空：%d", s.Pending())
	}
}

// 清空后切换成功，且切换本身很快；读始终放行且看到已提交的写。
func TestSwitchCommitsAndReadsStayConsistent(t *testing.T) {
	s := mounted(t)
	var data atomic.Int64
	l, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	// 写线程在租约内提交一次写入。
	if err := l.Do(func() error { data.Store(7); return nil }); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { l.End(); close(done) }()
	start := time.Now()
	if err := s.SwitchReadOnly(time.Second); err != nil {
		t.Fatalf("写清空后应切换成功：%v", err)
	}
	<-done
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("切换耗时过长：%v", elapsed)
	}
	var seen int64
	if err := s.Read(func() error { seen = data.Load(); return nil }); err != nil {
		t.Fatalf("只读状态读应放行：%v", err)
	}
	if seen != 7 {
		t.Fatalf("读应看到已提交的写：%d", seen)
	}
}

// 切换期间到达的写被受理，不会成为“失败写”。
func TestWritesDuringSwitchAreAdmitted(t *testing.T) {
	s := mounted(t)
	held, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	var failed atomic.Int64
	var readOnly atomic.Int64
	var issued atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup

	// 写线程：在切换等待期间持续提交写，必须全部成功；切换提交之后
	// 的写只能以 ErrReadOnly 被拒，不能出现“切换导致的”失败。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			issued.Add(1)
			err := s.Write(func() error { return nil })
			switch {
			case err == nil:
			case errors.Is(err, model.ErrReadOnly):
				readOnly.Add(1)
			default:
				failed.Add(1)
			}
		}
	}()

	// 切换线程：等待 held 清空。
	go func() {
		time.Sleep(40 * time.Millisecond)
		held.End()
	}()
	if err := s.SwitchReadOnly(time.Second); err != nil {
		t.Fatalf("应在 1 秒内切换：%v", err)
	}
	close(stop)
	wg.Wait()
	if issued.Load() == 0 {
		t.Fatal("测试期间应有写被受理")
	}
	if failed.Load() != 0 {
		t.Fatalf("切换期间不应出现切换导致的写失败：%d/%d", failed.Load(), issued.Load())
	}
	if readOnly.Load() == issued.Load() {
		t.Fatal("切换提交前应有写成功受理")
	}
}

// 计数边界长期运行不退化：租约与聚合计数混合、错误 DoneWrite 不造成
// 下溢，计数始终精确，切换判定不受异常影响。
func TestAccountingLongRun(t *testing.T) {
	s := mounted(t)
	// 错误的 DoneWrite（超过已登记的聚合写）不得下溢，也不得清零租约写。
	l, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	s.DoneWrite(1000)
	if s.Pending() != 1 {
		t.Fatalf("错误 DoneWrite 后仍有租约，计数应为 1：%d", s.Pending())
	}
	if err := s.SwitchReadOnly(0); !errors.Is(err, model.ErrInUse) {
		t.Fatalf("仍有租约时必须拒绝切换：%v", err)
	}
	l.End()
	l.End() // 重复结束只记账，不再减。
	if s.Pending() != 0 {
		t.Fatalf("重复结束不应变负：%d", s.Pending())
	}
	if s.AccountingErrors() == 0 {
		t.Fatal("重复结束与错误 DoneWrite 应被记账")
	}

	// 长时间、并发地混用两种计数，结束时必须精确归零。
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				l, err := s.AcquireWrite()
				if err != nil {
					t.Errorf("受理写失败：%v", err)
					return
				}
				s.TrackWrite(1)
				s.DoneWrite(1)
				l.End()
			}
		}()
	}
	wg.Wait()
	if s.Pending() != 0 {
		t.Fatalf("长期运行后计数应归零：%d", s.Pending())
	}
	if err := s.SwitchReadOnly(time.Second); err != nil {
		t.Fatal(err)
	}
}

// 计数边界：接近 MaxInt64 时饱和而不是回绕，切换仍被拒绝。
func TestPendingSaturatesAtBoundary(t *testing.T) {
	s := mounted(t)
	s.TrackWrite(math.MaxInt64)
	s.TrackWrite(math.MaxInt64) // 溢出时必须饱和，不能回绕为 0。
	if got := s.Pending(); got != math.MaxInt64 {
		t.Fatalf("计数应饱和：%d", got)
	}
	if err := s.SwitchReadOnly(0); !errors.Is(err, model.ErrInUse) {
		t.Fatalf("计数为正向时必须拒绝切换：%v", err)
	}
	s.DoneWrite(math.MaxInt64)
	if s.Pending() != 0 {
		t.Fatalf("一次性清空后应归零：%d", s.Pending())
	}
}

// 切换进行中并发发起另一个切换：只有一个能提交，另一个得到 ErrInUse。
func TestConcurrentSwitchSingleCommit(t *testing.T) {
	s := mounted(t)
	held, err := s.AcquireWrite()
	if err != nil {
		t.Fatal(err)
	}
	var okCount atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.SwitchReadOnly(time.Second); err == nil {
				okCount.Add(1)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	held.End()
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("只应有一次切换提交，实际 %d", okCount.Load())
	}
	if !s.Options().ReadOnly {
		t.Fatal("应已只读")
	}
}
