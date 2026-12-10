package inode

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"gofs/internal/block"
	"gofs/internal/model"
)

// TestFSCreateDeleteLifecycle 基本生命周期与计数对账。
func TestFSCreateDeleteLifecycle(t *testing.T) {
	f := NewFS(8)
	ino, err := f.CreateData("/a.txt", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if ino < 0 {
		t.Fatalf("inode 非法：%d", ino)
	}
	if got, err := f.Read("/a.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("读内容错误：%q %v", got, err)
	}
	if id, err := f.Lookup("/a.txt"); err != nil || id != ino {
		t.Fatalf("Lookup 不符：%d %v（want %d）", id, err, ino)
	}
	if f.UsedInodes() != 1 || f.FileCount() != 1 || f.AvailableInodes() != 7 {
		t.Fatalf("计数异常 used=%d files=%d avail=%d", f.UsedInodes(), f.FileCount(), f.AvailableInodes())
	}
	// 同名独占创建必须失败，且不泄漏新 inode。
	if _, err := f.Create("/a.txt"); !errors.Is(err, model.ErrExist) {
		t.Fatalf("同名创建应 ErrExist：%v", err)
	}
	if f.UsedInodes() != 1 {
		t.Fatalf("同名失败后 inode 泄漏：used=%d", f.UsedInodes())
	}
	// 非法路径。
	for _, p := range []string{"", "a.txt", "/", "/dir/a", "/../a", "/a/"} {
		if _, err := f.Create(p); !errors.Is(err, model.ErrBadOption) {
			t.Fatalf("路径 %q 应 ErrBadOption，实得 %v", p, err)
		}
	}
	if probs := f.Audit(); len(probs) != 0 {
		t.Fatalf("失败尝试后 Audit 非空：%v", probs)
	}
	// 删除后回收。
	if err := f.Delete("/a.txt"); err != nil {
		t.Fatal(err)
	}
	if f.UsedInodes() != 0 || f.AvailableInodes() != 8 || f.FileCount() != 0 {
		t.Fatalf("删除后计数异常 used=%d avail=%d files=%d", f.UsedInodes(), f.AvailableInodes(), f.FileCount())
	}
	if _, err := f.Read("/a.txt"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("删除后读应 NotFound：%v", err)
	}
	if err := f.Delete("/a.txt"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("重复删除应 NotFound：%v", err)
	}
	if probs := f.Audit(); len(probs) != 0 {
		t.Fatalf("删除后 Audit 非空：%v", probs)
	}
}

// TestFSConcurrentSameNameExactlyOneWinner 64 个 goroutine 同时创建同名
// 文件：恰有一个成功，其余 ErrExist；成功后只有一个 inode 被占用，
// 失败者不留下任何分配。
func TestFSConcurrentSameNameExactlyOneWinner(t *testing.T) {
	f := NewFS(64)
	const g = 64
	start := make(chan struct{})
	var ok, exist, other atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := f.Create("/same")
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, model.ErrExist):
				exist.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || exist.Load() != g-1 || other.Load() != 0 {
		t.Fatalf("同名竞争结果异常 ok=%d exist=%d other=%d", ok.Load(), exist.Load(), other.Load())
	}
	if f.UsedInodes() != 1 || f.FileCount() != 1 {
		t.Fatalf("赢家后计数异常 used=%d files=%d", f.UsedInodes(), f.FileCount())
	}
	if probs := f.Audit(); len(probs) != 0 {
		t.Fatalf("同名竞争后 Audit：%v", probs)
	}
	if err := f.Delete("/same"); err != nil {
		t.Fatal(err)
	}
	if f.UsedInodes() != 0 {
		t.Fatalf("删除赢家后仍泄漏 %d", f.UsedInodes())
	}
}

// TestFSBoundedPoolAccounting 小容量池被并发打满时，失败只能是
// ErrNoSpace，且任何时刻 Used 不超过容量；全部删除后整池回收。
func TestFSBoundedPoolAccounting(t *testing.T) {
	const capN = 32
	f := NewFS(capN)
	const g = 64
	var wg sync.WaitGroup
	var noSpace, ok atomic.Int64
	start := make(chan struct{})
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < 50; i++ {
				path := uniquePath(w, i)
				_, err := f.Create(path)
				if err == nil {
					ok.Add(1)
					if f.UsedInodes() > capN {
						t.Errorf("Used 超过容量：%d", f.UsedInodes())
					}
					_ = f.Delete(path)
					continue
				}
				if errors.Is(err, model.ErrNoSpace) {
					noSpace.Add(1)
					continue
				}
				t.Errorf("意外错误 %v", err)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if ok.Load() == 0 {
		t.Fatal("应有成功的创建")
	}
	if f.UsedInodes() != 0 || f.AvailableInodes() != capN {
		t.Fatalf("循环结束后未整池回收：used=%d avail=%d", f.UsedInodes(), f.AvailableInodes())
	}
	if probs := f.Audit(); len(probs) != 0 {
		t.Fatalf("有界池压测后 Audit：%v", probs)
	}
	st := f.Stats()
	if st.CreateOK != st.DeleteOK {
		t.Fatalf("建删计数不平衡 create=%d delete=%d", st.CreateOK, st.DeleteOK)
	}
	t.Logf("有界池：成功 %d，NoSpace %d（真实容量压力，不计入泄漏）", ok.Load(), noSpace.Load())
}

func uniquePath(w, i int) string {
	// 用原子序号风格的确定性唯一名字，避免同 worker 内与跨 worker 冲突。
	return "/p-" + itoa(w) + "-" + itoa(i)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}

// TestFSSaveOpenRoundTripMemDevice 用带 CRC 的内存块设备做快照往返，
// 重启实例的计数/内容/审计必须与原实例一致。
func TestFSSaveOpenRoundTripMemDevice(t *testing.T) {
	dev := block.NewMem(64, StoreBlockSize)
	f := NewFS(256)
	f.SetDevice(dev)
	paths := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		p := "/m-" + itoa(i)
		if _, err := f.CreateData(p, []byte("data-"+itoa(i))); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	for i := 0; i < 20; i++ {
		if err := f.Delete(paths[i]); err != nil {
			t.Fatal(err)
		}
	}
	if probs := f.Audit(); len(probs) != 0 {
		t.Fatal(probs)
	}
	wantAvail := f.AvailableInodes()
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	f2, err := OpenFS(dev)
	if err != nil {
		t.Fatal(err)
	}
	if f2.AvailableInodes() != wantAvail || f2.UsedInodes() != 30 {
		t.Fatalf("重启计数不符 avail=%d want=%d used=%d", f2.AvailableInodes(), wantAvail, f2.UsedInodes())
	}
	if probs := f2.Audit(); len(probs) != 0 {
		t.Fatalf("重启实例 Audit：%v", probs)
	}
	if got, err := f2.Read("/m-49"); err != nil || string(got) != "data-49" {
		t.Fatalf("重启后内容错误：%q %v", got, err)
	}
	if _, err := f2.Read("/m-0"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("已删除文件重启后不应存在：%v", err)
	}
	disk, err := RecountDisk(dev)
	if err != nil {
		t.Fatal(err)
	}
	if disk.DistinctInodes != 30 || disk.AvailableByDisk != wantAvail {
		t.Fatalf("磁盘对账异常：%+v wantAvail=%d", disk, wantAvail)
	}
}
