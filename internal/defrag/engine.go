package defrag

import (
	"context"
	"errors"
	"hash/crc32"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
)

// Config 是在线整理引擎的参数。所有阈值都有与题面一一对应的默认值。
type Config struct {
	// UnitBytes 一个布局单位对应的字节数（规模场景 1MiB；真实小数据测试用 4096）。
	UnitBytes int64
	// StartDegree 启动阈值（题面 0.08）。
	StartDegree float64
	// StopDegree 停止阈值（题面要求 <0.05，默认 0.045 留余量）。
	StopDegree float64
	// BudgetBytes 单轮搬迁字节上限（题面 20GB）。
	BudgetBytes int64
	// PackUnits 每个打包批次累积的有效单位目标长度。
	PackUnits int64
	// QuantumBytes 限速量子字节数（默认 1MiB；延迟模型用同一参数）。
	QuantumBytes int64
	// Mover 数据搬迁实现；nil 用 ModelMover（记账型）。
	Mover Mover
	// Plane 前台读的数据面（与 Mover 背后的存储一致）；nil 时 Read 不可用。
	Plane DataPlane
	// Throttle 限速/自适应控制器；nil 按 QuantumBytes 建默认值。
	Throttle *Throttle
	// EventSink 可选的进度事件回调。
	EventSink func(Event)
	// Now 时间源（测试可注入）；nil 用 time.Now。
	Now func() time.Time
}

// Event 是整理过程中的进度事件。
type Event struct {
	Kind       string  `json:"kind"` // run-start|batch|run-done|stop
	RunID      int64   `json:"runId"`
	Batch      int     `json:"batch"`
	Message    string  `json:"message,omitempty"`
	Degree     float64 `json:"degree"`
	MovedBytes int64   `json:"movedBytes"`
}

// Report 是一轮整理的结果与可观测指标。
type Report struct {
	RunID            int64     `json:"runId"`
	StartedAt        time.Time `json:"startedAt"`
	FinishedAt       time.Time `json:"finishedAt"`
	Duration         string    `json:"duration"`
	DurationNS       int64     `json:"durationNs"`
	DegreeBefore     float64   `json:"degreeBefore"`
	DegreeAfter      float64   `json:"degreeAfter"`
	FreeDegreeBefore float64   `json:"freeDegreeBefore"`
	FreeDegreeAfter  float64   `json:"freeDegreeAfter"`
	SegmentsBefore   int       `json:"segmentsBefore"`
	SegmentsAfter    int       `json:"segmentsAfter"`
	Batches          int       `json:"batches"`
	Moves            int       `json:"moves"`
	MovedUnits       int64     `json:"movedUnits"`
	MovedBytes       int64     `json:"movedBytes"`
	BudgetBytes      int64     `json:"budgetBytes"`
	StopReason       string    `json:"stopReason"`
	ThrottleYields   int64     `json:"throttleYields"`
	FinalGap         string    `json:"finalGap"`
}

// Run 是一次在途整理（单飞共享）。
type Run struct {
	ID     int64
	done   chan struct{}
	report *Report
	err    error
}

// Engine 是在线碎片整理引擎：规划、打包搬迁、原子映射切换、读者排空、
// 预算与限速全部在一条可并发调用的路径上；同一时刻只允许一轮整理，
// 并发的 Compact 调用加入同一次运行并拿到同一份报告。
type Engine struct {
	cfg      Config
	dir      *Directory
	alloc    *Allocator
	throttle *Throttle
	now      func() time.Time

	compMu sync.Mutex
	active *Run
	runSeq atomic.Int64

	totalMovedBytes atomic.Int64
}

// NewEngine 在给定目录与分配器上建引擎并填充默认配置。
func NewEngine(dir *Directory, alloc *Allocator, cfg Config) *Engine {
	if cfg.UnitBytes <= 0 {
		cfg.UnitBytes = 1 << 20
	}
	if cfg.StartDegree <= 0 {
		cfg.StartDegree = 0.08
	}
	if cfg.StopDegree <= 0 {
		cfg.StopDegree = 0.045
	}
	if cfg.StopDegree >= cfg.StartDegree {
		cfg.StopDegree = cfg.StartDegree * 0.56 // 0.08 -> 0.0448
	}
	if cfg.BudgetBytes <= 0 {
		cfg.BudgetBytes = 20 << 30
	}
	if cfg.PackUnits <= 0 {
		cfg.PackUnits = 512
	}
	if cfg.QuantumBytes <= 0 {
		cfg.QuantumBytes = 1 << 20
	}
	if cfg.Mover == nil {
		cfg.Mover = &ModelMover{}
	}
	th := cfg.Throttle
	if th == nil {
		th = NewThrottle(ThrottleConfig{
			QuantumBytes: cfg.QuantumBytes,
			UnitBytes:    cfg.UnitBytes,
		})
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Engine{cfg: cfg, dir: dir, alloc: alloc, throttle: th, now: now}
}

// Directory / Allocator / Throttle / UnitBytes 暴露给同模块测试与验收命令。
func (e *Engine) Directory() *Directory { return e.dir }
func (e *Engine) Allocator() *Allocator { return e.alloc }
func (e *Engine) Throttle() *Throttle   { return e.throttle }
func (e *Engine) UnitBytes() int64      { return e.cfg.UnitBytes }
func (e *Engine) Plane() DataPlane      { return e.cfg.Plane }

// Degree 返回当前题面口径碎片度。
func (e *Engine) Degree() float64 {
	return e.currentLayout().Degree()
}

// FreeDegree 返回当前空闲空间外部碎片度。
func (e *Engine) FreeDegree() float64 {
	return e.currentLayout().FreeDegree()
}

func (e *Engine) currentLayout() *Layout {
	segs := e.dir.All()
	occ := make([]Extent, 0, len(segs))
	for _, s := range segs {
		occ = append(occ, s.Loc)
	}
	return &Layout{Total: e.alloc.Total(), Occupied: occ}
}

// TotalMovedBytes 返回跨轮累计搬迁字节。
func (e *Engine) TotalMovedBytes() int64 { return e.totalMovedBytes.Load() }

func (e *Engine) emit(ev Event) {
	if e.cfg.EventSink != nil {
		e.cfg.EventSink(ev)
	}
}

// Compact 执行一轮在线整理，直到碎片度 <= StopDegree、预算用尽或无收益。
// 并发调用单飞：所有调用方共享同一次运行的结果。
func (e *Engine) Compact(ctx context.Context) (*Report, error) {
	e.compMu.Lock()
	if e.active != nil {
		r := e.active
		e.compMu.Unlock()
		select {
		case <-r.done:
			return r.report, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r := &Run{ID: e.runSeq.Add(1), done: make(chan struct{})}
	e.active = r
	e.compMu.Unlock()

	rep, err := e.runCompact(ctx, r.ID)
	r.report, r.err = rep, err
	close(r.done)

	e.compMu.Lock()
	e.active = nil
	e.compMu.Unlock()
	return rep, err
}

func (e *Engine) runCompact(ctx context.Context, runID int64) (*Report, error) {
	start := e.now()
	layoutBefore := e.currentLayout()
	rep := &Report{
		RunID:            runID,
		StartedAt:        start,
		DegreeBefore:     layoutBefore.Degree(),
		FreeDegreeBefore: layoutBefore.FreeDegree(),
		SegmentsBefore:   e.dir.Count(),
		BudgetBytes:      e.cfg.BudgetBytes,
	}
	budgetUnits := e.cfg.BudgetBytes / e.cfg.UnitBytes
	if budgetUnits <= 0 {
		budgetUnits = 1
	}
	movedUnits := int64(0)
	done := make(map[int64]struct{})

	e.emit(Event{Kind: "run-start", RunID: runID, Degree: rep.DegreeBefore})

	for {
		if err := ctx.Err(); err != nil {
			rep.StopReason = "canceled"
			e.finishReport(rep, start)
			return rep, err
		}
		cur := e.currentLayout()
		if cur.Degree() <= e.cfg.StopDegree {
			rep.StopReason = "degree-target"
			break
		}
		// 以当前最大空闲游程作为本批目的区的硬上限：碎片很碎时
		// 自动缩小批次，保证每批都能落盘，而不是固定 512 单位导致空转。
		var maxGap int64
		for _, g := range e.alloc.FreeExtents() {
			if g.Len > maxGap {
				maxGap = g.Len
			}
		}
		batch, packLen, err := e.planBatch(done, movedUnits, budgetUnits, maxGap)
		if err == ErrNoBenefit {
			rep.StopReason = "no-benefit"
			break
		}
		if err == ErrBudgetExceeded {
			rep.StopReason = "budget"
			break
		}
		if errors.Is(err, model.ErrNoSpace) {
			rep.StopReason = "no-space"
			break
		}
		if err != nil {
			e.finishReport(rep, start)
			return rep, err
		}

		// 分配紧凑目的游程（一批段的有效数据相邻打包）。
		dst, err := e.alloc.Alloc(packLen)
		if err != nil {
			rep.StopReason = "no-space"
			break
		}

		switches := make(map[int64]Extent, len(batch))
		oldLocs := make(map[int64]Extent, len(batch))
		offset := int64(0)
		var batchLive int64
		for _, seg := range batch {
			sub := Extent{Start: dst.Start + offset, Len: seg.Live}
			offset += seg.Live
			oldLocs[seg.ID] = seg.Loc
			e.dir.MarkState(seg.ID, SegMoving)

			live, sum, merr := e.cfg.Mover.Relocate(
				ctx, seg, seg.Loc, sub, e.throttle.QuantumUnits(),
				func() error { return e.throttle.BeforeQuantum(ctx) })
			if merr != nil {
				// 本批尚未发布映射：目的区归还，段状态回滚，已提交的前序批次保留。
				_ = e.alloc.Free(dst)
				for _, s := range batch {
					e.dir.MarkState(s.ID, SegActive)
				}
				e.finishReport(rep, start)
				return rep, merr
			}
			if sum != seg.Sum {
				_ = e.alloc.Free(dst)
				for _, s := range batch {
					e.dir.MarkState(s.ID, SegActive)
				}
				e.finishReport(rep, start)
				return rep, ErrChecksumMismatch
			}
			switches[seg.ID] = sub
			done[seg.ID] = struct{}{}
			batchLive += live
			rep.Moves++
		}

		// 原子发布：所有段同时切到新位置（快照一次替换）。
		e.dir.Switch(switches, SegSwitched)
		// 排空解析到旧位置的在读请求，然后才能回收源区间。
		e.dir.DrainReaders()
		// 回收源区间并与相邻空隙合并——这是碎片度真正下降的一步。
		for id, old := range oldLocs {
			if ferr := e.alloc.Free(old); ferr != nil {
				// 记账错误不应静默：返回让验收暴露。
				e.finishReport(rep, start)
				return rep, ferr
			}
			e.dir.MarkPacked(id, true)
			e.dir.MarkState(id, SegActive)
		}

		movedUnits += batchLive
		rep.Batches++
		rep.MovedUnits = movedUnits
		rep.MovedBytes = movedUnits * e.cfg.UnitBytes
		e.totalMovedBytes.Add(rep.MovedBytes)
		deg := e.Degree()
		e.emit(Event{
			Kind: "batch", RunID: runID, Batch: rep.Batches,
			Degree: deg, MovedBytes: rep.MovedBytes,
			Message: "batch packed",
		})
	}

	rep.DegreeAfter = e.Degree()
	rep.FreeDegreeAfter = e.FreeDegree()
	rep.SegmentsAfter = e.dir.Count()
	rep.ThrottleYields = e.throttle.YieldCount()
	rep.FinalGap = e.throttle.CurrentGap().String()
	if rep.StopReason == "" {
		rep.StopReason = "completed"
	}
	e.finishReport(rep, start)
	e.emit(Event{Kind: "run-done", RunID: runID, Degree: rep.DegreeAfter, MovedBytes: rep.MovedBytes, Message: rep.StopReason})
	return rep, nil
}

func (e *Engine) finishReport(rep *Report, start time.Time) {
	rep.FinishedAt = e.now()
	d := rep.FinishedAt.Sub(start)
	rep.Duration = d.String()
	rep.DurationNS = d.Nanoseconds()
}

// Read 经版本化映射读一个段的内容；off 为段内字节偏移，p 为读取缓冲。
// 先取排空读锁再取快照：这样凡是解析到旧位置的读者都持有读锁，
// 整理方的 DrainReaders 必须等其读完才能回收源区间，关闭了
// “取快照与进入读临界区之间”的窗口。
func (e *Engine) Read(id int64, off int64, p []byte) (int, error) {
	if e.cfg.Plane == nil {
		return 0, ErrNoDataPlane
	}
	if off < 0 || len(p) == 0 {
		return 0, model.ErrBadOption
	}
	e.dir.EnterRead()
	defer e.dir.LeaveRead()
	snap := e.dir.Snapshot()
	loc, ok := snap.Resolve(id)
	if !ok {
		return 0, model.ErrNotFound
	}
	return e.cfg.Plane.ReadAt(loc.Start*e.cfg.UnitBytes+off, p)
}

// ReadChecksum 读取段的全部有效字节并返回 CRC32（一致性校验用）。
func (e *Engine) ReadChecksum(id int64) (uint32, int64, error) {
	e.dir.EnterRead()
	defer e.dir.LeaveRead()
	snap := e.dir.Snapshot()
	loc, ok := snap.Resolve(id)
	if !ok {
		return 0, 0, model.ErrNotFound
	}
	live, _ := snap.Live(id)
	if live <= 0 {
		return snap.SumMust(id), 0, nil
	}
	nbytes := live * e.cfg.UnitBytes
	buf := make([]byte, nbytes)
	n, err := e.cfg.Plane.ReadAt(loc.Start*e.cfg.UnitBytes, buf)
	if err != nil {
		return 0, 0, err
	}
	if int64(n) != nbytes {
		return 0, 0, ErrShortIO
	}
	return crc32.ChecksumIEEE(buf), nbytes, nil
}

// CycleReport 是边界循环中单个周期的记录。
type CycleReport struct {
	Cycle        int     `json:"cycle"`
	DegreeBefore float64 `json:"degreeBefore"`
	Action       string  `json:"action"` // run|skip
	DegreeAfter  float64 `json:"degreeAfter,omitempty"`
	MovedBytes   int64   `json:"movedBytes,omitempty"`
	StopReason   string  `json:"stopReason,omitempty"`
}

// LoopReport 是长期边界运行的汇总。
type LoopReport struct {
	Cycles     int           `json:"cycles"`
	Runs       int           `json:"runs"`
	Skips      int           `json:"skips"`
	MaxDegree  float64       `json:"maxDegree"`
	MinDegree  float64       `json:"minDegree"`
	CyclesLog  []CycleReport `json:"cyclesLog"`
	DurationNS int64         `json:"durationNs"`
}

// RunBoundaryLoop 跑 cycles 个“churn → 判定 → 必要时整理”周期。
// churn 负责在每周期注入后台碎片（增删段）；滞回判定保证处于
// (Stop,Start) 带内时不启动整理，从而在碎片边界长期运行也不抖动。
func (e *Engine) RunBoundaryLoop(ctx context.Context, cycles int, churn func(cycle int) error, h Hysteresis) (*LoopReport, error) {
	start := e.now()
	out := &LoopReport{Cycles: cycles, CyclesLog: make([]CycleReport, 0, cycles)}
	for c := 0; c < cycles; c++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if churn != nil {
			if err := churn(c); err != nil {
				return out, err
			}
		}
		before := e.Degree()
		rec := CycleReport{Cycle: c, DegreeBefore: before}
		if before > out.MaxDegree {
			out.MaxDegree = before
		}
		if c == 0 || before < out.MinDegree {
			out.MinDegree = before
		}
		if h.Evaluate(before) == ActionSkip {
			rec.Action = "skip"
			rec.DegreeAfter = before
			out.Skips++
		} else {
			rep, err := e.Compact(ctx)
			if err != nil {
				return out, err
			}
			rec.Action = "run"
			rec.DegreeAfter = rep.DegreeAfter
			rec.MovedBytes = rep.MovedBytes
			rec.StopReason = rep.StopReason
			out.Runs++
			if rep.DegreeAfter > out.MaxDegree {
				out.MaxDegree = rep.DegreeAfter
			}
			if rep.DegreeAfter < out.MinDegree || c == 0 {
				out.MinDegree = rep.DegreeAfter
			}
		}
		out.CyclesLog = append(out.CyclesLog, rec)
	}
	out.DurationNS = e.now().Sub(start).Nanoseconds()
	return out, nil
}

// SortedSegments 返回按 ID 排序的段副本（验收/测试用）。
func SortedSegments(dir *Directory) []*Segment {
	ss := dir.All()
	sort.Slice(ss, func(i, j int) bool { return ss[i].ID < ss[j].ID })
	return ss
}
