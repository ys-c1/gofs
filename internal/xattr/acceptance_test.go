package xattr

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/model"
)

// storyMax 是题面复现场景里单节点的属性上限。
const storyMax = 2

// TestStoryThirdAttr 完整复现题面：已设 2 个属性，第 3 个必须明确报错、
// 读不到、计数仍为 2；修复后的实现不得出现“返回成功却落表失败”。
func TestStoryThirdAttr(t *testing.T) {
	s := New()
	const ino = 1
	if err := s.Set(ino, "user.a", []byte("x"), storyMax); err != nil {
		t.Fatalf("第 1 个属性写入失败：%v", err)
	}
	if err := s.Set(ino, "user.b", []byte("y"), storyMax); err != nil {
		t.Fatalf("第 2 个属性写入失败：%v", err)
	}

	err := s.Set(ino, "user.c", []byte("z"), storyMax)
	if !errors.Is(err, model.ErrNoSpace) {
		t.Fatalf("第 3 个属性超上限应返回 model.ErrNoSpace，实际：%v", err)
	}
	if _, err := s.Get(ino, "user.c"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("被拒绝的第 3 个属性应读不到（ErrNotFound），实际：%v", err)
	}
	if got := s.Count(ino); got != 2 {
		t.Fatalf("计数必须与实际一致为 2，实际：%d", got)
	}
	if keys := s.List(ino); !slices.Equal(keys, []string{"user.a", "user.b"}) {
		t.Fatalf("属性名列表不符：%v", keys)
	}

	// 上限处覆盖已有键：成功、值更新、计数不变。
	if err := s.Set(ino, "user.a", []byte("x2"), storyMax); err != nil {
		t.Fatalf("覆盖已有属性不应受上限阻挡：%v", err)
	}
	if v, err := s.Get(ino, "user.a"); err != nil || string(v) != "x2" {
		t.Fatalf("覆盖后读到错误值：%q %v", v, err)
	}
	if got := s.Count(ino); got != 2 {
		t.Fatalf("覆盖不应改变计数，实际：%d", got)
	}

	// 删除释放名额后，新键可以写入并读到。
	if err := s.Remove(ino, "user.b"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if err := s.Set(ino, "user.c", []byte("z"), storyMax); err != nil {
		t.Fatalf("删除后释放名额，第 3 个键应可写入：%v", err)
	}
	if v, err := s.Get(ino, "user.c"); err != nil || string(v) != "z" {
		t.Fatalf("补位属性读不到或值错：%q %v", v, err)
	}
	if got := s.Count(ino); got != 2 {
		t.Fatalf("补位后计数应为 2，实际：%d", got)
	}
}

// TestInvalidArguments 保留骨架既有参数校验与不存在语义。
func TestInvalidArguments(t *testing.T) {
	s := New()
	for _, tc := range []struct {
		ino int
		key string
		val []byte
	}{
		{-1, "k", []byte("v")},
		{1, "", []byte("v")},
		{1, "k", nil},
		{1, "k", []byte{}},
	} {
		if err := s.Set(tc.ino, tc.key, tc.val, 10); !errors.Is(err, model.ErrBadOption) {
			t.Fatalf("非法参数 %+v 应返回 ErrBadOption，实际：%v", tc, err)
		}
	}
	if _, err := s.Get(1, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("空节点 Get 应 ErrNotFound，实际：%v", err)
	}
	if err := s.Remove(1, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("空节点 Remove 应 ErrNotFound，实际：%v", err)
	}
}

// TestValueCopyIsolation 验证 Set/Get 都做副本，调用方复用缓冲区不会污染表内数据。
func TestValueCopyIsolation(t *testing.T) {
	s := New()
	buf := []byte("original")
	if err := s.Set(1, "k", buf, 4); err != nil {
		t.Fatal(err)
	}
	buf[0] = 'X'
	got, err := s.Get(1, "k")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("写入副本被调用方修改污染：%q", got)
	}
	got[0] = 'Y'
	got2, _ := s.Get(1, "k")
	if string(got2) != "original" {
		t.Fatalf("读取副本被调用方修改污染：%q", got2)
	}
}

// TestZeroValueStore 验证零值 Store 也能直接使用（不依赖 New）。
func TestZeroValueStore(t *testing.T) {
	var s Store
	if err := s.Set(7, "k", []byte("v"), 1); err != nil {
		t.Fatalf("零值 Store Set 失败：%v", err)
	}
	if v, err := s.Get(7, "k"); err != nil || string(v) != "v" {
		t.Fatalf("零值 Store Get 异常：%q %v", v, err)
	}
	if s.Count(7) != 1 {
		t.Fatalf("零值 Store Count=%d", s.Count(7))
	}
	if keys := s.List(7); !slices.Equal(keys, []string{"k"}) {
		t.Fatalf("零值 Store List=%v", keys)
	}
}

// TestCountMatchesListAfterSequence 用独立期望表做预言机，验证任意
// 写/覆盖/删序列后 Count 与 List 及实际键值完全一致。
func TestCountMatchesListAfterSequence(t *testing.T) {
	s := New()
	want := map[int]map[string][]byte{}
	const max = 5
	for step := 0; step < 3000; step++ {
		ino := 1 + step%4
		m := want[ino]
		if m == nil {
			m = map[string][]byte{}
			want[ino] = m
		}
		key := fmt.Sprintf("k%02d", step%12)
		switch step % 4 {
		case 0, 1:
			val := []byte(fmt.Sprintf("v-%d", step))
			err := s.Set(ino, key, val, max)
			if _, exists := m[key]; !exists && len(m) >= max {
				if !errors.Is(err, model.ErrNoSpace) {
					t.Fatalf("step %d 应超限报错，实际 %v", step, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("step %d 写入失败：%v", step, err)
			}
			m[key] = append([]byte(nil), val...)
		case 2:
			if err := s.Remove(ino, key); err != nil {
				if _, ok := m[key]; ok {
					t.Fatalf("step %d 删除失败但期望存在：%v", step, err)
				}
				continue
			}
			delete(m, key)
			if len(m) == 0 {
				delete(want, ino)
			}
		case 3:
			got, err := s.Get(ino, key)
			if exp, ok := m[key]; ok {
				if err != nil || !slices.Equal(got, exp) {
					t.Fatalf("step %d 读值不一致：%q %v vs %q", step, got, err, exp)
				}
			} else if !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("step %d 不存在键应 ErrNotFound，实际 %v", step, err)
			}
		}
		if !xaReconcile(t, s, want, ino) {
			return
		}
	}
	for ino, m := range want {
		if !xaReconcileNode(t, s, ino, m) {
			return
		}
	}
}

func xaReconcile(t *testing.T, s *Store, want map[int]map[string][]byte, activeIno int) bool {
	t.Helper()
	return xaReconcileNode(t, s, activeIno, want[activeIno])
}

func xaReconcileNode(t *testing.T, s *Store, ino int, wantM map[string][]byte) bool {
	t.Helper()
	keys := s.List(ino)
	if s.Count(ino) != len(wantM) || len(keys) != len(wantM) {
		t.Errorf("ino=%d 计数不一致：Count=%d List=%d 期望=%d", ino, s.Count(ino), len(keys), len(wantM))
		return false
	}
	wantKeys := make([]string, 0, len(wantM))
	for k := range wantM {
		wantKeys = append(wantKeys, k)
	}
	sort.Strings(wantKeys)
	if !slices.Equal(keys, wantKeys) {
		t.Errorf("ino=%d 键集合不一致：%v vs %v", ino, keys, wantKeys)
		return false
	}
	for k, exp := range wantM {
		got, err := s.Get(ino, k)
		if err != nil || !slices.Equal(got, exp) {
			t.Errorf("ino=%d key=%s 值不一致：%q %v vs %q", ino, k, got, err, exp)
			return false
		}
	}
	return true
}

// TestConcurrentSetBoundary 并发设置时结果一致：恰好上限个成功，其余明确超限，
// 成功的键全部可读，计数与列表一致。配合 go test -race 运行。
func TestConcurrentSetBoundary(t *testing.T) {
	s := New()
	const ino = 1
	const workers, perWorker, max = 64, 8, 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := map[string]string{}
	var okN, noSpaceN, otherN int64

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				key := fmt.Sprintf("w%02d-k%02d", w, i)
				val := fmt.Sprintf("v-%d-%d", w, i)
				err := s.Set(ino, key, []byte(val), max)
				mu.Lock()
				switch {
				case err == nil:
					okN++
					success[key] = val
				case errors.Is(err, model.ErrNoSpace):
					noSpaceN++
				default:
					otherN++
				}
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	if otherN != 0 {
		t.Fatalf("并发写入出现非预期错误 %d 次", otherN)
	}
	if okN != int64(max) {
		t.Fatalf("恰好 %d 个新键成功，实际 %d（超限 %d）", max, okN, noSpaceN)
	}
	if noSpaceN != int64(workers*perWorker-max) {
		t.Fatalf("超限次数应为 %d，实际 %d", workers*perWorker-max, noSpaceN)
	}
	if c := s.Count(ino); c != max {
		t.Fatalf("并发后 Count=%d，期望 %d", c, max)
	}
	if keys := s.List(ino); len(keys) != max {
		t.Fatalf("并发后 List 长度=%d，期望 %d（%v）", len(keys), max, keys)
	}
	for key, want := range success {
		got, err := s.Get(ino, key)
		if err != nil {
			t.Fatalf("成功键 %s 读不到：%v", key, err)
		}
		if string(got) != want {
			t.Fatalf("键 %s 值不一致：%q vs %q", key, got, want)
		}
	}
}

// TestConcurrentHotKeyOverwrite 多 goroutine 并发覆盖同一键不得撕裂，
// 最终值必须是某次写入的值。
func TestConcurrentHotKeyOverwrite(t *testing.T) {
	s := New()
	const ino = 2
	if err := s.Set(ino, "hot", []byte("init"), 4); err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	var wg sync.WaitGroup
	for w := 0; w < 32; w++ {
		tag := fmt.Sprintf("tag-%02d", w)
		tags[tag] = true
		wg.Add(1)
		go func(tag string) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if err := s.Set(ino, "hot", []byte(tag), 4); err != nil {
					t.Errorf("热键覆盖失败：%v", err)
					return
				}
			}
		}(tag)
	}
	wg.Wait()
	got, err := s.Get(ino, "hot")
	if err != nil {
		t.Fatalf("热键读取失败：%v", err)
	}
	if !tags[string(got)] {
		t.Fatalf("热键最终值 %q 不属于任何一次写入", got)
	}
	if c := s.Count(ino); c != 1 {
		t.Fatalf("同键覆盖不应增加计数，Count=%d", c)
	}
}

// TestConcurrentMixedWorkload 在写/覆盖/删/读混合并发下保证无竞态、无 panic、
// 不突破上限，静止点计数与实际一致。
func TestConcurrentMixedWorkload(t *testing.T) {
	s := New()
	const ino = 9
	for i := 0; i < 8; i++ {
		if err := s.Set(ino, fmt.Sprintf("base-%d", i), []byte("b"), 8); err != nil {
			t.Fatal(err)
		}
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 400 && !stop.Load(); i++ {
				key := fmt.Sprintf("base-%d", (w+i)%8)
				switch i % 4 {
				case 0:
					_ = s.Set(ino, key, []byte(fmt.Sprintf("w%d-i%d", w, i)), 8)
				case 1:
					_, _ = s.Get(ino, key)
				case 2:
					_ = s.Remove(ino, key)
					_ = s.Set(ino, key, []byte("reborn"), 8)
				default:
					_ = s.List(ino)
				}
			}
		}(w)
	}
	for i := 0; i < 20; i++ {
		time.Sleep(5 * time.Millisecond)
		s.mu.RLock()
		live := len(s.attrs[ino])
		s.mu.RUnlock()
		if live > 8 {
			t.Fatalf("混合负载中属性数突破上限：%d", live)
		}
	}
	stop.Store(true)
	wg.Wait()
	if c, n := s.Count(ino), len(s.List(ino)); c != n || c != 8 {
		t.Fatalf("混合负载结束后 Count=%d List=%d，期望均为 8", c, n)
	}
	for _, k := range s.List(ino) {
		if _, err := s.Get(ino, k); err != nil {
			t.Fatalf("终态键 %s 不可读：%v", k, err)
		}
	}
}

// TestLatencyBudget 验证单次读写 p99 远低于 1ms。
func TestLatencyBudget(t *testing.T) {
	s := New()
	const ino, keys = 1, 1024
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("k%04d", i%keys)
		_ = s.Set(ino, k, []byte("warm"), keys)
		_, _ = s.Get(ino, k)
	}
	const n = 10000
	setD := make([]time.Duration, 0, n)
	getD := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("k%04d", i%keys)
		v := []byte(fmt.Sprintf("v%08d", i))
		t0 := time.Now()
		_ = s.Set(ino, k, v, keys)
		setD = append(setD, time.Since(t0))
		t0 = time.Now()
		_, _ = s.Get(ino, k)
		getD = append(getD, time.Since(t0))
	}
	for name, ds := range map[string][]time.Duration{"Set": setD, "Get": getD} {
		p99 := xaPercentile(ds, 0.99)
		mean := xaMean(ds)
		t.Logf("%s p50=%v p99=%v max=%v mean=%v", name,
			xaPercentile(ds, 0.5), p99, xaMax(ds), mean)
		if p99 > time.Millisecond {
			t.Fatalf("%s p99=%v 超过 1ms 预算", name, p99)
		}
		if mean > 250*time.Microsecond {
			t.Fatalf("%s 均值=%v 异常偏高", name, mean)
		}
	}
}

// TestBoundaryChurnLongRun 在属性数上限处长期往返，计数不漂移、性能不退化。
func TestBoundaryChurnLongRun(t *testing.T) {
	s := New()
	const ino, max = 4, 8
	keys := make([]string, max)
	for i := range keys {
		keys[i] = fmt.Sprintf("b%02d", i)
		if err := s.Set(ino, keys[i], []byte("seed"), max); err != nil {
			t.Fatal(err)
		}
	}
	for r := 0; r < 20000; r++ {
		idx := r % max
		if r%2 == 0 {
			if err := s.Set(ino, keys[idx], []byte(fmt.Sprintf("v-%d", r)), max); err != nil {
				t.Fatalf("轮 %d 覆盖失败：%v", r, err)
			}
		} else {
			if err := s.Remove(ino, keys[idx]); err != nil {
				t.Fatalf("轮 %d 删除失败：%v", r, err)
			}
			nk := fmt.Sprintf("r%06d", r)
			if err := s.Set(ino, nk, []byte("x"), max); err != nil {
				t.Fatalf("轮 %d 补写失败：%v", r, err)
			}
			keys[idx] = nk
		}
		if r%1000 == 0 {
			if c, n := s.Count(ino), len(s.List(ino)); c != max || n != max {
				t.Fatalf("轮 %d 边界计数漂移：Count=%d List=%d", r, c, n)
			}
		}
	}
	if c := s.Count(ino); c != max {
		t.Fatalf("长稳结束 Count=%d，期望 %d", c, max)
	}
	for _, k := range s.List(ino) {
		if _, err := s.Get(ino, k); err != nil {
			t.Fatalf("长稳后键 %s 不可读：%v", k, err)
		}
	}
}

// TestMemoryFootprint 装载代表性负载后存活堆必须远低于 32MB。
func TestMemoryFootprint(t *testing.T) {
	s := New()
	const nodes, perNode, valBytes = 4000, 8, 64
	for n := 0; n < nodes; n++ {
		for a := 0; a < perNode; a++ {
			key := fmt.Sprintf("attr-%04d-%02d", n, a)
			val := make([]byte, valBytes)
			for j := range val {
				val[j] = byte((n*31 + a*7 + j) & 0xff)
			}
			if err := s.Set(n+1, key, val, perNode); err != nil {
				t.Fatalf("装载失败：%v", err)
			}
		}
	}
	total := 0
	for n := 0; n < nodes; n++ {
		total += s.Count(n + 1)
	}
	if total != nodes*perNode {
		t.Fatalf("负载属性数=%d，期望 %d", total, nodes*perNode)
	}
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	t.Logf("32000 属性负载 GC 后 HeapAlloc=%.2f MiB", float64(ms.HeapAlloc)/1024/1024)
	if ms.HeapAlloc > 32<<20 {
		t.Fatalf("存活堆 %d 字节超过 32MB 上限", ms.HeapAlloc)
	}
	runtime.KeepAlive(s)
}

func xaPercentile(ds []time.Duration, q float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(q)*float64(len(sorted))+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func xaMean(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	var sum int64
	for _, d := range ds {
		sum += int64(d)
	}
	return time.Duration(sum / int64(len(ds)))
}

func xaMax(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		if d > m {
			m = d
		}
	}
	return m
}
