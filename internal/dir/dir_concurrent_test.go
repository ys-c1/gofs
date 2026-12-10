package dir

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gofs/internal/dirfault"
	"gofs/internal/model"
)

// sortDurations 升序排序延迟样本。
func sortDurations(d []time.Duration) {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
}

// percentile 返回 q 分位延迟（q∈[0,1]），样本会被复制，不改动入参。
func percentile(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sortDurations(s)
	idx := int(float64(len(s)-1)*q + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}

func mustLink(tb testing.TB, d *Table, path string, inode int) {
	tb.Helper()
	if err := d.Link(path, inode); err != nil {
		tb.Fatalf("Link(%s,%d) 失败：%v", path, inode, err)
	}
}

// TestCreateUnlinkSemantics 覆盖独占创建、删除与全部错误分支，
// 并校验 Len 计数与树遍历一致。
func TestCreateUnlinkSemantics(t *testing.T) {
	d := New()
	if d.Len() != 1 {
		t.Fatalf("新建表应只有根记录，Len=%d", d.Len())
	}

	// 父目录不存在：与旧 Link 行为一致，返回 ErrNotFound。
	if err := d.Create("/missing/f", 1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("父目录缺失应 ErrNotFound，got %v", err)
	}

	mustLink(t, d, "/d", 10)
	if err := d.Create("/d/f", 1); err != nil {
		t.Fatalf("首次独占创建应成功：%v", err)
	}
	if err := d.Create("/d/f", 2); !errors.Is(err, model.ErrExist) {
		t.Fatalf("同名再创建应 ErrExist，got %v", err)
	}
	if ino, err := d.Lookup("/d/f"); err != nil || ino != 1 {
		t.Fatalf("同名创建后应解析到赢家 inode 1：%d %v", ino, err)
	}

	// 非法参数。
	for _, p := range []string{"relative", "/", ""} {
		if err := d.Create(p, 1); !errors.Is(err, model.ErrBadOption) {
			t.Fatalf("Create(%q) 应 ErrBadOption，got %v", p, err)
		}
	}
	if err := d.Create("/d/bad", -1); !errors.Is(err, model.ErrBadOption) {
		t.Fatalf("负 inode 应 ErrBadOption，got %v", err)
	}

	// 删除与重复删除。
	if err := d.Unlink("/d/f"); err != nil {
		t.Fatalf("Unlink 应成功：%v", err)
	}
	if err := d.Unlink("/d/f"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("重复删除应 ErrNotFound，got %v", err)
	}
	if _, err := d.Lookup("/d/f"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("删除后 Lookup 应 ErrNotFound，got %v", err)
	}

	// 非空目录不允许直接删除。
	mustLink(t, d, "/d2", 20)
	if err := d.Create("/d2/f", 21); err != nil {
		t.Fatal(err)
	}
	if err := d.Unlink("/d2"); !errors.Is(err, model.ErrInUse) {
		t.Fatalf("非空目录删除应 ErrInUse，got %v", err)
	}
	if err := d.Unlink("/d2/f"); err != nil {
		t.Fatal(err)
	}
	if err := d.Unlink("/d2"); err != nil {
		t.Fatalf("空目录删除应成功：%v", err)
	}

	// 静止点：原子计数与实际树必须一致（根 1 + /d 1 = 2）。
	if d.Len() != 2 {
		t.Fatalf("Len=%d，期望 2（根 + /d）", d.Len())
	}
	if got := d.CountTree(); got != 1 {
		t.Fatalf("CountTree=%d，期望 1（仅 /d）", got)
	}
	if es, err := d.Entries("/d"); err != nil || len(es) != 0 {
		t.Fatalf("/d 应已空：%v %v", es, err)
	}
	if _, err := d.Entries("/no-such-dir"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Entries 缺失目录应 ErrNotFound，got %v", err)
	}
}

// TestIncident120SameNameDistinctInodes 是题目事故的直接回归：
// 120 个进程各持不同 inode 与独有内容并发创建同名文件，
// 修复后恰有一个名字、指向唯一 inode、读到的内容就是赢家写入的内容，
// 且 dirfault.Conflicts 检出的同名异 inode 冲突数为 0。
func TestIncident120SameNameDistinctInodes(t *testing.T) {
	const nProc = 120
	const rounds = 3

	for round := 0; round < rounds; round++ {
		d := New()
		mustLink(t, d, "/shared", 900+round)

		var contentMu sync.RWMutex
		content := make(map[int][]byte)

		start := make(chan struct{})
		var wg sync.WaitGroup
		type attempt struct {
			gid     int
			ino     int
			err     error
			payload string
		}
		results := make(chan attempt, nProc)

		for g := 0; g < nProc; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				ino := 10000 + round*1000 + g // 每个进程一个不同 inode
				payload := fmt.Sprintf("round=%d process=%03d 独有内容:%s",
					round, g, strings.Repeat("z", 24))
				contentMu.Lock()
				content[ino] = []byte(payload)
				contentMu.Unlock()

				err := d.Create("/shared/name", ino)
				results <- attempt{gid: g, ino: ino, err: err, payload: payload}
			}(g)
		}
		close(start)
		wg.Wait()
		close(results)

		var attempts []attempt
		winners, existFail := 0, 0
		var winner attempt
		for a := range results {
			attempts = append(attempts, a)
			switch {
			case a.err == nil:
				winners++
				winner = a
			case errors.Is(a.err, model.ErrExist):
				existFail++
			default:
				t.Fatalf("round %d gid %d 非预期错误：%v", round, a.gid, a.err)
			}
		}
		if winners != 1 {
			t.Fatalf("round %d：同名创建成功数=%d，期望恰好 1（冲突根因未消除）", round, winners)
		}
		if existFail != nProc-1 {
			t.Fatalf("round %d：ErrExist 数=%d，期望 %d", round, existFail, nProc-1)
		}

		// 名字 -> 唯一 inode。
		boundIno, err := d.Lookup("/shared/name")
		if err != nil {
			t.Fatalf("赢家名字应可解析：%v", err)
		}
		if boundIno != winner.ino {
			t.Fatalf("名字绑定 inode=%d，赢家 inode=%d，不一致", boundIno, winner.ino)
		}

		// inode -> 内容必须是赢家自己写入的那份，而不是其他进程的覆盖值。
		contentMu.RLock()
		got := string(content[boundIno])
		contentMu.RUnlock()
		if got != winner.payload {
			t.Fatalf("名字与内容不一致：读到 %q，赢家写入 %q", got, winner.payload)
		}

		// 目录里该名字只有一个目录项；用仓库自带的冲突检测器核对。
		entries, err := d.Entries("/shared")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name != "name" || entries[0].Inode != winner.ino {
			t.Fatalf("/shared 目录项异常：%+v", entries)
		}
		faultEntries := make([]dirfault.Entry, len(entries))
		for i, e := range entries {
			faultEntries[i] = dirfault.Entry{Name: e.Name, Inode: e.Inode}
		}
		if conflicts := dirfault.Conflicts(faultEntries); len(conflicts) != 0 {
			t.Fatalf("同名异 inode 冲突次数应为 0，检出 %v", conflicts)
		}
		if lost := dirfault.Lost([]string{"name"}, []string{entries[0].Name}); lost != 0 {
			t.Fatalf("期望名字缺失数=%d，实际 %d", 0, lost)
		}
		if problems := d.Audit(); len(problems) != 0 {
			t.Fatalf("Table 计数审计应一致：%v", problems)
		}
		st := d.Stats()
		if st.Creates != 1 || st.ExistFailures != int64(nProc-1) {
			t.Fatalf("统计不符：%+v", st)
		}

		// 大量并发读者反复读该名字，必须始终拿到赢家内容。
		var rwg sync.WaitGroup
		errCh := make(chan string, 32)
		for r := 0; r < 32; r++ {
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				for i := 0; i < 200; i++ {
					ino, err := d.Lookup("/shared/name")
					if err != nil || ino != winner.ino {
						errCh <- fmt.Sprintf("读者解析异常 ino=%d err=%v", ino, err)
						return
					}
					contentMu.RLock()
					got := string(content[ino])
					contentMu.RUnlock()
					if got != winner.payload {
						errCh <- fmt.Sprintf("读者读到被覆盖内容：%q", got)
						return
					}
				}
			}()
		}
		rwg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}
	}
}

// TestFilesFacadeNameContentAtomic 验证 Files 内容绑定门面在 120 路同名
// 并发创建下同样保证名字与内容一致，且失败尝试不留可达内容。
func TestFilesFacadeNameContentAtomic(t *testing.T) {
	// 父目录缺失时直接返回 ErrNotFound，且不产生名字。
	fs0 := NewFiles()
	if _, err := fs0.CreateFile("/missing/name", []byte("x")); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("缺父目录应 ErrNotFound，got %v", err)
	}

	fs := NewFiles()
	if err := fs.Table().Link("/data", 1); err != nil {
		t.Fatal(err)
	}
	const nProc = 120
	start := make(chan struct{})
	var wg sync.WaitGroup
	type result struct {
		gid     int
		ino     int
		err     error
		payload string
	}
	resCh := make(chan result, nProc)
	for g := 0; g < nProc; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			payload := fmt.Sprintf("files-facade-winner-check-%03d", g)
			ino, err := fs.CreateFile("/data/name", []byte(payload))
			resCh <- result{gid: g, ino: ino, err: err, payload: payload}
		}(g)
	}
	close(start)
	wg.Wait()
	close(resCh)

	var winner result
	winners := 0
	for r := range resCh {
		if r.err == nil {
			winners++
			winner = r
		} else if !errors.Is(r.err, model.ErrExist) {
			t.Fatalf("意外错误 gid=%d：%v", r.gid, r.err)
		}
	}
	if winners != 1 {
		t.Fatalf("Files 同名创建赢家数=%d，期望 1", winners)
	}
	got, ino, err := fs.ReadFile("/data/name")
	if err != nil {
		t.Fatal(err)
	}
	if ino != winner.ino || string(got) != winner.payload {
		t.Fatalf("Files 名字/内容不一致：ino=%d(赢家%d) content=%q(赢家%q)",
			ino, winner.ino, got, winner.payload)
	}
	if err := fs.UnlinkFile("/data/name"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.ReadFile("/data/name"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("删除后 ReadFile 应 ErrNotFound，got %v", err)
	}
	if es, _ := fs.Table().Entries("/data"); len(es) != 0 {
		t.Fatalf("删除后 /data 应无条目：%+v", es)
	}
}

// TestNaiveTwoStepCreateReproducesDuplicate 用确定性的两步交错复现事故
// 根因：检查同名与插入分属两个非原子步骤，120 个创建者都在插入前通过了
// 检查，目录槽位里留下 120 个同名、不同 inode 的项；dirfault 必须能检出。
// 这是根因回归对照，生产路径（Table.Create）不允许这种交错。
func TestNaiveTwoStepCreateReproducesDuplicate(t *testing.T) {
	const nProc = 120

	// 朴素目录：允许同名多槽（事故中的目录形态）。
	type slot struct {
		name  string
		inode int
	}
	var slots []slot
	naiveExists := func(name string) bool {
		for _, s := range slots {
			if s.name == name {
				return true
			}
		}
		return false
	}

	// 第一步：所有进程先做“检查”——此刻目录为空，全部通过。
	checks := make([]bool, nProc)
	for g := 0; g < nProc; g++ {
		checks[g] = naiveExists("name")
	}
	for _, ok := range checks {
		if ok {
			t.Fatal("交错开始前目录应为空")
		}
	}
	// 第二步：所有进程各自插入自己的 inode（检查与插入之间的竞争窗口）。
	for g := 0; g < nProc; g++ {
		slots = append(slots, slot{name: "name", inode: 20000 + g})
	}

	fe := make([]dirfault.Entry, len(slots))
	for i, s := range slots {
		fe[i] = dirfault.Entry{Name: s.name, Inode: s.inode}
	}
	conflicts := dirfault.Conflicts(fe)
	if len(conflicts) != 1 || conflicts[0] != "name" {
		t.Fatalf("朴素实现应复现 1 个同名冲突 name，got %v", conflicts)
	}

	// 对照：同样的 120 次并发创建走 Table.Create，冲突为 0。
	d := New()
	mustLink(t, d, "/d", 1)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var okN, existN atomic.Int64
	for g := 0; g < nProc; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			switch err := d.Create("/d/name", 30000+g); {
			case err == nil:
				okN.Add(1)
			case errors.Is(err, model.ErrExist):
				existN.Add(1)
			default:
				t.Errorf("对照创建意外错误：%v", err)
			}
		}(g)
	}
	close(start)
	wg.Wait()
	if okN.Load() != 1 || existN.Load() != nProc-1 {
		t.Fatalf("修复后对照：成功=%d 冲突失败=%d，期望 1/%d", okN.Load(), existN.Load(), nProc-1)
	}
	if cs := dirfault.Conflicts(mustFaultEntries(t, d, "/d")); len(cs) != 0 {
		t.Fatalf("修复后冲突应为 0：%v", cs)
	}
}

func mustFaultEntries(t *testing.T, d *Table, dir string) []dirfault.Entry {
	t.Helper()
	es, err := d.Entries(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]dirfault.Entry, len(es))
	for i, e := range es {
		out[i] = dirfault.Entry{Name: e.Name, Inode: e.Inode}
	}
	return out
}

// TestCreateDeleteInterleaveAccounting 验证并发删除与创建交错时，
// 实际目录项总数始终等于“基线 + 成功创建数 - 成功删除数”。
//
// A 段：生产者-消费者，4000 个唯一名由 16 个创建者产出、16 个删除者
// 精确删除，每个名字恰好建一次删一次。
//
// B 段：32 协程混合“唯一名创建 / 共享名创建 / 共享名删除”，成功与失败
// 都计数，静止点用树遍历独立核对对账恒等式。
func TestCreateDeleteInterleaveAccounting(t *testing.T) {
	// ---- A：生产者/消费者精确对账 ----
	d := New()
	mustLink(t, d, "/work", 7)

	const creators = 16
	const perCreator = 250
	const total = creators * perCreator

	names := make(chan string, 1024)
	var createdOK, unlinkedOK, deleterErr atomic.Int64
	var dwg sync.WaitGroup
	for i := 0; i < 16; i++ {
		dwg.Add(1)
		go func() {
			defer dwg.Done()
			for p := range names {
				if err := d.Unlink(p); err != nil {
					deleterErr.Add(1)
					t.Errorf("删除 %s 失败：%v", p, err)
					return
				}
				unlinkedOK.Add(1)
			}
		}()
	}

	var cwg sync.WaitGroup
	var seq atomic.Int64
	for c := 0; c < creators; c++ {
		cwg.Add(1)
		go func(c int) {
			defer cwg.Done()
			for i := 0; i < perCreator; i++ {
				n := seq.Add(1)
				path := fmt.Sprintf("/work/f%05d", n)
				if err := d.Create(path, 50000+int(n)); err != nil {
					t.Errorf("创建 %s 失败：%v", path, err)
					return
				}
				createdOK.Add(1)
				names <- path
			}
		}(c)
	}
	cwg.Wait()
	close(names)
	dwg.Wait()

	if createdOK.Load() != int64(total) || unlinkedOK.Load() != int64(total) || deleterErr.Load() != 0 {
		t.Fatalf("A 段计数异常 created=%d unlinked=%d delErr=%d total=%d",
			createdOK.Load(), unlinkedOK.Load(), deleterErr.Load(), total)
	}
	// 基线记录：根 "/" 与目录 "/work"。所有文件已删。
	if d.Len() != 2 {
		t.Fatalf("A 段结束 Len=%d，期望 2", d.Len())
	}
	if got := d.CountTree(); got != 1 {
		t.Fatalf("A 段结束 CountTree=%d，期望 1（仅 /work），存在孤儿/幻影项", got)
	}
	if es, _ := d.Entries("/work"); len(es) != 0 {
		t.Fatalf("/work 残留 %d 项", len(es))
	}

	// ---- B：共享名与唯一名混沌交错，按成功操作对账 ----
	d2 := New()
	mustLink(t, d2, "/mix", 1)
	var okCreate, okUnlink, existN, notFoundN atomic.Int64
	const G = 32
	const perG = 500
	start := make(chan struct{})
	var wg sync.WaitGroup
	var inoSeq atomic.Int64
	errCh := make(chan string, 64)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < perG; i++ {
				switch i % 3 {
				case 0: // 唯一名创建（必然成功）
					path := fmt.Sprintf("/mix/u%d_%d", g, i)
					if err := d2.Create(path, 60000+int(inoSeq.Add(1))); err != nil {
						errCh <- fmt.Sprintf("唯一名创建失败 %s: %v", path, err)
						return
					}
					okCreate.Add(1)
				case 1: // 共享名独占创建（竞争，成功者 1 个/轮窗口内可能反复删建）
					err := d2.Create("/mix/shared", 777)
					switch {
					case err == nil:
						okCreate.Add(1)
					case errors.Is(err, model.ErrExist):
						existN.Add(1)
					default:
						errCh <- fmt.Sprintf("共享创建意外错误: %v", err)
					}
				case 2: // 共享名删除（与创建交错）
					err := d2.Unlink("/mix/shared")
					switch {
					case err == nil:
						okUnlink.Add(1)
					case errors.Is(err, model.ErrNotFound):
						notFoundN.Add(1)
					default:
						errCh <- fmt.Sprintf("共享删除意外错误: %v", err)
					}
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}

	// 独立核对：/mix 的直接子项数必须等于 成功创建 - 成功删除。
	children, err := d2.Entries("/mix")
	if err != nil {
		t.Fatal(err)
	}
	wantChildren := okCreate.Load() - okUnlink.Load()
	if int64(len(children)) != wantChildren {
		t.Fatalf("/mix 实际目录项=%d，对账期望=%d（create=%d unlink=%d）",
			len(children), wantChildren, okCreate.Load(), okUnlink.Load())
	}
	// 全表口径：根 + /mix 基线 + /mix 下子项。
	if wantLen := int64(2) + wantChildren; d2.Len() != int(wantLen) {
		t.Fatalf("Len=%d，对账期望 %d", d2.Len(), wantLen)
	}
	if got := d2.CountTree(); int64(got) != 1+wantChildren {
		t.Fatalf("CountTree=%d，对账期望 %d", got, 1+wantChildren)
	}
	// 共享名在任何时刻最多一个目录项（map 唯一性的最终证据）。
	shared := 0
	for _, e := range children {
		if e.Name == "shared" {
			shared++
		}
	}
	if shared > 1 {
		t.Fatalf("共享名出现 %d 个目录项", shared)
	}
	t.Logf("B 段对账：成功创建=%d 成功删除=%d 同名冲突失败=%d 删除未命中=%d 目录项=%d",
		okCreate.Load(), okUnlink.Load(), existN.Load(), notFoundN.Load(), len(children))
}

// runLatencyWorkload 执行混合目录操作负载并返回全部操作延迟样本。
func runLatencyWorkload(t *testing.T, d *Table, goroutines, perG int, hotSingleDir bool) []time.Duration {
	t.Helper()
	const dirs = 8
	for p := 0; p < dirs; p++ {
		mustLink(t, d, fmt.Sprintf("/p%d", p), 100+p)
		for k := 0; k < 128; k++ {
			mustLink(t, d, fmt.Sprintf("/p%d/seed%d", p, k), 1000+p*128+k)
		}
	}
	mustLink(t, d, "/hot", 500)
	mustLink(t, d, "/hot/name", 501)

	// 预热：把调度、map 增长、缓存等冷启动因素排除在测量外。
	for i := 0; i < 4000; i++ {
		_, _ = d.Lookup("/p0/seed0")
		_, _ = d.Lookup("/p0/missing-warmup")
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var sampleMu sync.Mutex
	var samples []time.Duration
	var inoSeq atomic.Int64
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			ds := make([]time.Duration, 0, perG)
			for i := 0; i < perG; i++ {
				p := (g + i) % dirs
				base := fmt.Sprintf("/p%d", p)
				switch i % 6 {
				case 0: // 命中查找
					s := time.Now()
					_, _ = d.Lookup(fmt.Sprintf("%s/seed%d", base, (g*7+i)%128))
					ds = append(ds, time.Since(s))
				case 1: // 未命中查找
					s := time.Now()
					_, _ = d.Lookup(fmt.Sprintf("%s/miss-%d-%d", base, g, i))
					ds = append(ds, time.Since(s))
				case 2: // 唯一名字创建后立即删除（只计创建延迟）
					path := fmt.Sprintf("%s/c%d_%d", base, g, i)
					s := time.Now()
					if err := d.Create(path, int(inoSeq.Add(1))); err != nil {
						t.Errorf("负载创建失败 %s: %v", path, err)
					}
					ds = append(ds, time.Since(s))
					_ = d.Unlink(path)
				case 3: // 目录列举（快照分配）
					s := time.Now()
					_, _ = d.Entries(base)
					ds = append(ds, time.Since(s))
				case 4: // 热名字并发读
					s := time.Now()
					_, _ = d.Lookup("/hot/name")
					ds = append(ds, time.Since(s))
				case 5: // 同一路径独占创建竞争（仅首个成功）
					s := time.Now()
					_ = d.Create("/hot/race", int(inoSeq.Add(1)))
					ds = append(ds, time.Since(s))
				}
			}
			sampleMu.Lock()
			samples = append(samples, ds...)
			sampleMu.Unlock()
		}(g)
	}
	close(start)
	wg.Wait()
	return samples
}

// TestSLA_MixedOpsP99Under20ms 题目验收线：并发混合目录操作 p99 ≤ 20ms。
// 实测样本数约 3.8 万，日志给出 p50/p90/p99/p999/max 作为量级证据。
func TestSLA_MixedOpsP99Under20ms(t *testing.T) {
	d := New()
	samples := runLatencyWorkload(t, d, 32, 1200, false)
	if len(samples) < 1000 {
		t.Fatalf("样本数异常：%d", len(samples))
	}
	p50 := percentile(samples, 0.50)
	p90 := percentile(samples, 0.90)
	p99 := percentile(samples, 0.99)
	p999 := percentile(samples, 0.999)
	maxD := percentile(samples, 1.0)
	t.Logf("混合目录操作 n=%d p50=%s p90=%s p99=%s p999=%s max=%s",
		len(samples), p50, p90, p99, p999, maxD)
	if p99 > 20*time.Millisecond {
		t.Fatalf("目录操作 p99=%s 超过 20ms 预算（事故基线 180ms）", p99)
	}
	if p50 > 2*time.Millisecond {
		t.Fatalf("p50=%s 远超内存目录表应有的微秒量级，疑似锁竞争/扫描退化", p50)
	}
}

// TestSLA_HotDirectoryContentionP99Under20ms 最坏竞争形态：64 协程对
// 同一个热目录持续“唯一名字创建 + 删除”，所有写操作串行在同一把目录锁上，
// 这正是事故中目录操作 p99 飙升的竞争结构；要求 p99 仍 ≤ 20ms。
func TestSLA_HotDirectoryContentionP99Under20ms(t *testing.T) {
	d := New()
	mustLink(t, d, "/hot", 1)
	const G = 64
	const N = 1000

	start := make(chan struct{})
	var wg sync.WaitGroup
	var sampleMu sync.Mutex
	var samples []time.Duration
	var seq atomic.Int64
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			ds := make([]time.Duration, 0, N*2)
			for i := 0; i < N; i++ {
				path := fmt.Sprintf("/hot/u%d_%d", g, i)
				s := time.Now()
				if err := d.Create(path, int(seq.Add(1))); err != nil {
					t.Errorf("热目录创建失败 %s: %v", path, err)
					return
				}
				ds = append(ds, time.Since(s))

				s = time.Now()
				if err := d.Unlink(path); err != nil {
					t.Errorf("热目录删除失败 %s: %v", path, err)
					return
				}
				ds = append(ds, time.Since(s))
			}
			sampleMu.Lock()
			samples = append(samples, ds...)
			sampleMu.Unlock()
		}(g)
	}
	close(start)
	wg.Wait()

	p50 := percentile(samples, 0.50)
	p99 := percentile(samples, 0.99)
	p999 := percentile(samples, 0.999)
	maxD := percentile(samples, 1.0)
	t.Logf("单热目录竞争 n=%d p50=%s p99=%s p999=%s max=%s",
		len(samples), p50, p99, p999, maxD)
	if p99 > 20*time.Millisecond {
		t.Fatalf("热目录竞争 p99=%s 超过 20ms 预算", p99)
	}

	// 全部名字成对建删后，热目录必须为空、计数回到基线。
	if es, err := d.Entries("/hot"); err != nil || len(es) != 0 {
		t.Fatalf("热目录收尾异常：%d 项 %v", len(es), err)
	}
	if d.Len() != 2 { // 根 + /hot
		t.Fatalf("收尾 Len=%d，期望 2", d.Len())
	}
}

// TestLongRunSoakNoGrowthNoDegrade 长期交错运行：大量“建-删”循环后
// (1) 目录项数量回到基线、无异常增长；(2) 堆与 goroutine 不泄漏；
// (3) 分批耗时不随轮次退化；(4) 每轮静止点冲突审计为 0。
func TestLongRunSoakNoGrowthNoDegrade(t *testing.T) {
	d := New()
	mustLink(t, d, "/soak", 1)

	const G = 16
	const rounds = 120
	const perWorker = 20

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	goroutinesBefore := runtime.NumGoroutine()

	batchDurs := make([]time.Duration, 0, rounds)
	for r := 0; r < rounds; r++ {
		var wg sync.WaitGroup
		begin := time.Now()
		for g := 0; g < G; g++ {
			wg.Add(1)
			go func(g, r int) {
				defer wg.Done()
				for k := 0; k < perWorker; k++ {
					path := fmt.Sprintf("/soak/r%d_g%d_k%d", r, g, k)
					if err := d.Create(path, r*100000+g*100+k); err != nil {
						t.Errorf("soak 创建失败 %s: %v", path, err)
						return
					}
					if err := d.Unlink(path); err != nil {
						t.Errorf("soak 删除失败 %s: %v", path, err)
						return
					}
				}
				// 同一 worker 反复对同名建删，验证名字复用与计数平衡。
				same := fmt.Sprintf("/soak/s%d", g)
				if err := d.Create(same, 900000+g); err != nil {
					t.Errorf("同名循环创建失败: %v", err)
					return
				}
				if err := d.Unlink(same); err != nil {
					t.Errorf("同名循环删除失败: %v", err)
					return
				}
			}(g, r)
		}
		wg.Wait()
		batchDurs = append(batchDurs, time.Since(begin))

		if r%20 == 19 {
			es, err := d.Entries("/soak")
			if err != nil {
				t.Fatal(err)
			}
			if len(es) != 0 {
				t.Fatalf("第 %d 轮后 /soak 残留 %d 项（数量异常增长）", r+1, len(es))
			}
			if cs := dirfault.Conflicts(mustFaultEntries(t, d, "/soak")); len(cs) != 0 {
				t.Fatalf("第 %d 轮冲突审计非空：%v", r+1, cs)
			}
			if d.Len() != 2 {
				t.Fatalf("第 %d 轮 Len=%d，期望基线 2", r+1, d.Len())
			}
		}
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	heapGrowth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	goroutinesAfter := runtime.NumGoroutine()

	first := append([]time.Duration(nil), batchDurs[:10]...)
	last := append([]time.Duration(nil), batchDurs[len(batchDurs)-10:]...)
	sortDurations(first)
	sortDurations(last)
	firstMed := first[len(first)/2]
	lastMed := last[len(last)/2]
	totalOps := rounds * G * (perWorker*2 + 2)
	t.Logf("soak 完成 ops≈%d；批次中位耗时 前10批=%s 末10批=%s；HeapAlloc %d->%d（增长 %d B）；goroutine %d->%d",
		totalOps, firstMed, lastMed, before.HeapAlloc, after.HeapAlloc, heapGrowth,
		goroutinesBefore, goroutinesAfter)

	if d.Len() != 2 || d.CountTree() != 1 {
		t.Fatalf("长期运行后目录计数异常 Len=%d CountTree=%d", d.Len(), d.CountTree())
	}
	if heapGrowth > 16<<20 {
		t.Fatalf("长期运行后存活堆增长 %d 字节，超过 16MiB，疑似目录项/内容泄漏", heapGrowth)
	}
	if goroutinesAfter > goroutinesBefore+2 {
		t.Fatalf("goroutine 数量增长 %d -> %d，疑似协程泄漏", goroutinesBefore, goroutinesAfter)
	}
	// 机器调度噪声留余量：末批中位不得超过首批中位的 8 倍。
	if lastMed > firstMed*8 {
		t.Fatalf("延迟随长期运行退化：前10批中位 %s，末10批中位 %s", firstMed, lastMed)
	}
	st := d.Stats()
	if st.Creates != st.Unlinks {
		t.Fatalf("建删计数不平衡 creates=%d unlinks=%d", st.Creates, st.Unlinks)
	}
}

// TestSnapshotAndTreeView 验证快照排序、Parent/Path 字段与目录遍历。
func TestSnapshotAndTreeView(t *testing.T) {
	d := New()
	mustLink(t, d, "/a", 1)
	mustLink(t, d, "/a/b", 2)
	mustLink(t, d, "/a/b/c", 3)
	mustLink(t, d, "/x", 4)

	snap := d.Snapshot()
	gotPaths := make([]string, len(snap))
	for i, e := range snap {
		gotPaths[i] = e.Path
	}
	wantPaths := []string{"/a", "/a/b", "/a/b/c", "/x"}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("快照路径顺序/内容不符：got %v want %v", gotPaths, wantPaths)
	}
	var ab *Entry
	for i := range snap {
		if snap[i].Path == "/a/b" {
			ab = &snap[i]
		}
	}
	if ab == nil || ab.Name != "b" || ab.Parent != "/a" || ab.Inode != 2 {
		t.Fatalf("/a/b 快照字段错误：%+v", ab)
	}
	es, err := d.Entries("/a/b")
	if err != nil || len(es) != 1 || es[0].Name != "c" || es[0].Inode != 3 {
		t.Fatalf("Entries(/a/b) 异常：%+v %v", es, err)
	}
	if d.Parent("/a/b/c") != "/a/b" || d.Parent("/a") != "/" {
		t.Fatalf("Parent 语义被破坏：%s %s", d.Parent("/a/b/c"), d.Parent("/a"))
	}
}
