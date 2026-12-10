package acl

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"gofs/internal/model"
)

// buildChain 建一条 / -> a -> b -> c 的目录链（继承深度 3 层）。
func buildChain(t *testing.T, m *Manager) [4]string {
	t.Helper()
	paths, err := makeChain(m)
	if err != nil {
		t.Fatalf("建链失败: %v", err)
	}
	return paths
}

// makeChain 建一条 / -> a -> b -> c 的目录链并返回全部路径。
func makeChain(m *Manager) ([4]string, error) {
	paths := [4]string{"/", "", "", ""}
	parent := "/"
	for i, name := range []string{"a", "b", "c"} {
		p, err := m.Create(parent, name)
		if err != nil {
			return paths, err
		}
		paths[i+1] = p
		parent = p
	}
	return paths, nil
}

// 父目录给继承写权限后，新建文件必须同时拿到读与写：写权限不为 0，读失败率为 0。
func TestInheritedWriteOnNewFile(t *testing.T) {
	m := NewManager()
	paths := buildChain(t, m)
	// 根目录：读、写均可继承。
	if err := m.Grant("/", 1, PermRead|PermWrite, true); err != nil {
		t.Fatal(err)
	}
	leaf, err := m.Create(paths[3], "file")
	if err != nil {
		t.Fatal(err)
	}

	failReads, failWrites := 0, 0
	for _, p := range append(paths[1:], leaf) {
		ok, err := m.Check(p, 1, PermRead)
		if err != nil || !ok {
			failReads++
		}
		ok, err = m.Check(p, 1, PermWrite)
		if err != nil || !ok {
			failWrites++
		}
	}
	if failReads != 0 || failWrites != 0 {
		t.Fatalf("继承链上读失败 %d 次、写失败 %d 次，应全部为 0", failReads, failWrites)
	}
	if perm, _ := m.Effective(leaf, 1); perm&PermWrite == 0 {
		t.Fatalf("新文件写权限为 0，实际 %d", perm)
	}
}

// 继承链到 3 层：每层各加一条可继承规则，合并结果必须包含全部 3 条，
// 再叠加直接规则后比直接规则多且完整。
func TestThreeLevelInheritanceMerge(t *testing.T) {
	m := NewManager()
	p := buildChain(t, m) // /, /a, /a/b, /a/c
	grants := map[string]int{
		p[1]: PermRead,  // /a 继承读
		p[2]: PermWrite, // /a/b 继承写
		p[3]: PermExec,  // /a/c 继承执行（对自身是直接规则）
	}
	for path, perm := range grants {
		if err := m.Grant(path, 7, perm, true); err != nil {
			t.Fatal(err)
		}
	}

	// 在叶子 c 上再建一个文件，继承深度正好 3 层。
	deep, err := m.Create(p[3], "d")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Effective(deep, 7)
	if err != nil {
		t.Fatal(err)
	}
	if want := PermRead | PermWrite | PermExec; got != want {
		t.Fatalf("3 层继承合并应为 %d（读|写|执行），实际 %d，少了 %d 项", want, got, want^got)
	}

	// 直接规则与继承规则并存：只给执行，合并后仍是读|写|执行（比直接规则多两项）。
	if err := m.Grant(deep, 7, PermExec, false); err != nil {
		t.Fatal(err)
	}
	got, _ = m.Effective(deep, 7)
	if got != PermRead|PermWrite|PermExec {
		t.Fatalf("直接+继承合并错误：%d", got)
	}

	// 纯函数版本同样要沿整条链合并，不能只看一层父目录。
	rules := []Rule{
		{Path: p[1], UID: 7, Perm: PermRead, Inherit: true},
		{Path: p[2], UID: 7, Perm: PermWrite, Inherit: true},
		{Path: p[3], UID: 7, Perm: PermExec, Inherit: true},
	}
	if got := Effective(rules, deep, 7); got != PermRead|PermWrite|PermExec {
		t.Fatalf("Effective 3 层合并错误：%d", got)
	}
}

// 非继承规则不下发；通配 UID -1 对所有用户生效。
func TestNonInheritAndWildcard(t *testing.T) {
	m := NewManager()
	p := buildChain(t, m)
	if err := m.Grant(p[1], 1, PermWrite, false); err != nil { // 只在 /a 本层
		t.Fatal(err)
	}
	if ok, _ := m.Check(p[2], 1, PermWrite); ok {
		t.Fatal("非继承规则不应下发到子目录")
	}
	if ok, _ := m.Check(p[1], 1, PermWrite); !ok {
		t.Fatal("直接规则应在本层生效")
	}
	if err := m.Grant("/", -1, PermRead, true); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []int{1, 2, 999} {
		if ok, _ := m.Check(p[3], uid, PermRead); !ok {
			t.Fatalf("通配规则应对 uid=%d 生效", uid)
		}
	}
}

// 目录边界："/a" 的继承规则不能作用于 "/ab"。
func TestAncestorBoundary(t *testing.T) {
	rules := []Rule{{Path: "/a", UID: 1, Perm: PermRead, Inherit: true}}
	if !Check(rules, "/a/b", 1, PermRead) {
		t.Fatal("/a/b 应继承 /a 的规则")
	}
	if Check(rules, "/ab", 1, PermRead) {
		t.Fatal("/a 不是 /ab 的祖先目录")
	}
	if !Check(rules, "/a", 1, PermRead) {
		t.Fatal("规则在声明路径自身应作为直接规则生效")
	}
}

// 检查耗时不超过 1ms。
func TestCheckLatency(t *testing.T) {
	m := NewManager()
	p := buildChain(t, m)
	if err := m.Grant("/", 1, PermRead|PermWrite, true); err != nil {
		t.Fatal(err)
	}
	const n = 2000
	for i := 0; i < n; i++ {
		start := time.Now()
		ok, err := m.Check(p[3], 1, PermRead|PermWrite)
		elapsed := time.Since(start)
		if err != nil || !ok {
			t.Fatalf("第 %d 次检查失败: %v", i, err)
		}
		if elapsed > time.Millisecond {
			t.Fatalf("第 %d 次检查耗时 %v，超过 1ms", i, elapsed)
		}
	}
}

// 并发创建：同名创建只能有一个成功，不同名节点全部可见且权限一致。
func TestConcurrentCreateConsistency(t *testing.T) {
	m := NewManager()
	var wg sync.WaitGroup
	const workers = 16
	// 同一路径竞争：恰好 1 个成功。
	success := make(chan struct{}, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := m.Create("/", "same"); err == nil && p == "/same" {
				success <- struct{}{}
			}
		}()
	}
	wg.Wait()
	close(success)
	if len(success) != 1 {
		t.Fatalf("同名并发创建成功数应为 1，实际 %d", len(success))
	}

	// 不同路径并发创建，全部成功且每个新节点权限一致。
	if err := m.Grant("/", 1, PermRead|PermWrite, true); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			p, err := m.Create("/", fmt.Sprintf("node%d", w))
			if err != nil {
				errs <- err
				return
			}
			perm, err := m.Effective(p, 1)
			if err != nil {
				errs <- err
				return
			}
			if perm != PermRead|PermWrite {
				errs <- fmt.Errorf("节点 %s 权限不一致: %d", p, perm)
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for w := 0; w < workers; w++ {
		if !m.Exist(fmt.Sprintf("/node%d", w)) {
			t.Fatalf("/node%d 丢失", w)
		}
	}
}

// 在 3 层继承边界上长期运行：反复建链、授权、检查，不 panic、不漂移。
func TestLongRunAtDepthThree(t *testing.T) {
	m := NewManager()
	if err := m.Grant("/", 1, PermRead|PermWrite, true); err != nil {
		t.Fatal(err)
	}
	const rounds = 500
	for r := 0; r < rounds; r++ {
		base := fmt.Sprintf("/r%d", r)
		if _, err := m.Create("/", fmt.Sprintf("r%d", r)); err != nil {
			t.Fatalf("round %d: %v", r, err)
		}
		cur := base
		var err error
		for _, name := range []string{"a", "b", "c"} {
			cur, err = m.Create(cur, name)
			if err != nil {
				t.Fatalf("round %d: %v", r, err)
			}
			perm, err := m.Effective(cur, 1)
			if err != nil {
				t.Fatalf("round %d: %v", r, err)
			}
			if perm != PermRead|PermWrite {
				t.Fatalf("round %d 深度节点权限漂移: %d", r, perm)
			}
		}
	}
}

func TestCreateAndGrantValidation(t *testing.T) {
	m := NewManager()
	for _, name := range []string{"", ".", "..", "a/b"} {
		if _, err := m.Create("/", name); err != model.ErrBadOption {
			t.Fatalf("非法名字 %q 应返回 ErrBadOption，实际 %v", name, err)
		}
	}
	if _, err := m.Create("/no/such/parent", "x"); err != model.ErrNotFound {
		t.Fatalf("父目录不存在应返回 ErrNotFound，实际 %v", err)
	}
	p, err := m.Create("/", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("/", "a"); err != model.ErrInUse {
		t.Fatalf("重复创建应返回 ErrInUse，实际 %v", err)
	}
	if err := m.Grant(p, 1, 8, false); err != model.ErrBadOption {
		t.Fatalf("越界权限位应报错，实际 %v", err)
	}
	if err := m.Grant("/missing", 1, PermRead, false); err != model.ErrNotFound {
		t.Fatalf("向不存在节点授权应报 ErrNotFound，实际 %v", err)
	}
	if _, err := m.Check("/missing", 1, PermRead); err != model.ErrNotFound {
		t.Fatalf("检查不存在路径应报 ErrNotFound，实际 %v", err)
	}
}

func TestParentOf(t *testing.T) {
	cases := map[string]string{
		"/":      "/",
		"/a":     "/",
		"/a/b":   "/a",
		"/a/b/c": "/a/b",
	}
	for in, want := range cases {
		if got := parentOf(in); got != want {
			t.Fatalf("parentOf(%q) = %q，want %q", in, got, want)
		}
	}
}

func BenchmarkCheckDepthThree(b *testing.B) {
	m := NewManager()
	p, err := makeChain(m)
	if err != nil {
		b.Fatal(err)
	}
	_ = m.Grant("/", 1, PermRead|PermWrite, true)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = m.Check(p[3], 1, PermRead|PermWrite)
	}
}
