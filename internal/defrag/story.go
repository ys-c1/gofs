package defrag

import (
	"fmt"
	"hash/crc32"
	"sync/atomic"
)

// Story 是按题面数字校准的确定性场景：
//
//	1600 个段、布局单位总长 20000 -> 碎片度 1600/20000 = 0.08；
//	其中 1200 个短段长度合计 3333（267 个长 2、933 个长 3）；
//	其余 400 段长度合计 16667（133 个长 41、267 个长 42）。
//
// 故障策略搬这 1200 段且不回收源段后：
//
//	碎片度 = (1600+1200)/(20000+3333) = 2800/23333 ≈ 0.120。
//
// 1 个布局单位 = 1MiB（UnitBytes），全量有效数据约 16800 单位 = 16GiB，
// 落在 20GB 搬迁预算内。
type Story struct {
	Config      StoryConfig
	Segments    []*Segment
	Extents     []Extent // 物理顺序的初始占用区间
	DeviceTotal int64
	TotalLive   int64 // 全部段有效单位之和
}

// StoryConfig 是场景参数（默认值即题面校准值）。
type StoryConfig struct {
	SegmentCount  int
	IncidentMoves int
	TotalUnits    int64
	SmallCount    int
	SmallSumUnits int64
	OtherCount    int
	OtherSumUnits int64
	TrailingGap   int64
	UnitBytes     int64
	BudgetBytes   int64
	StartDegree   float64
	StopDegree    float64
}

// DefaultStoryConfig 返回题面校准配置。
func DefaultStoryConfig() StoryConfig {
	return StoryConfig{
		SegmentCount:  1600,
		IncidentMoves: 1200,
		TotalUnits:    20000,
		SmallCount:    1200,
		SmallSumUnits: 3333,
		OtherCount:    400,
		OtherSumUnits: 16667,
		TrailingGap:   4096,
		UnitBytes:     1 << 20, // 1 MiB
		BudgetBytes:   20 << 30,
		StartDegree:   0.08,
		StopDegree:    0.045,
	}
}

// BuildStory 构造校准场景（纯确定性，无随机源）。
func BuildStory(cfg StoryConfig) *Story {
	if cfg.SegmentCount <= 0 {
		cfg = DefaultStoryConfig()
	}
	// 有序长度表：index 0 与末尾是“其他段”边界锚点；
	// 1..SmallCount 是短段；其后是其余长段。
	lengths := make([]int64, cfg.SegmentCount)
	// 短段：全部初始长度 2（和 2*1200=2400），把剩余 933 个单位
	// 依次 +1 给前 933 个 -> 933 个长 3、267 个长 2，和恰为 3333。
	for i := 0; i < cfg.SmallCount; i++ {
		lengths[1+i] = 2
	}
	need := cfg.SmallSumUnits - int64(2*cfg.SmallCount) // 933
	for i := int64(0); i < need; i++ {
		lengths[1+int(i)]++
	}
	// 其他段共 OtherCount 个，放在 index 0 与 [SmallCount+1, N-1]。
	// 先全部 41（和 16400），把剩余 267 单位加到最后 267 个其他段上。
	otherIdx := make([]int, 0, cfg.OtherCount)
	otherIdx = append(otherIdx, 0)
	for i := cfg.SmallCount + 1; i < cfg.SegmentCount; i++ {
		otherIdx = append(otherIdx, i)
	}
	for _, idx := range otherIdx {
		lengths[idx] = 41
	}
	needOther := cfg.OtherSumUnits - int64(41*cfg.OtherCount) // 267
	bumpStart := len(otherIdx) - int(needOther)
	for k := 0; k < int(needOther); k++ {
		lengths[otherIdx[bumpStart+k]]++
	}

	// 物理落点：段间留确定性正间隙（保证不相邻，游程数==段数），
	// 末尾留一条大空闲区供打包目的区分配。
	extents := make([]Extent, cfg.SegmentCount)
	cursor := int64(0)
	for i, L := range lengths {
		extents[i] = Extent{Start: cursor, Len: L}
		cursor += L
		if i < cfg.SegmentCount-1 {
			cursor += int64(1 + (i*13)%24) // 间隙 1..24
		}
	}
	deviceTotal := cursor + cfg.TrailingGap

	segs := make([]*Segment, cfg.SegmentCount)
	var totalLive int64
	for i, L := range lengths {
		live := L
		// 长段带约 20% 段内死空间；短段（题面的 1200 段）全部有效。
		if L > 10 {
			live = L - L/5
		}
		sum := crc32.ChecksumIEEE([]byte(fmt.Sprintf("gofs-defrag-story-%d-%d", i, L)))
		segs[i] = &Segment{
			ID:    int64(i),
			Loc:   extents[i],
			Live:  live,
			Sum:   sum,
			State: SegActive,
		}
		totalLive += live
	}
	return &Story{
		Config: cfg, Segments: segs, Extents: extents,
		DeviceTotal: deviceTotal, TotalLive: totalLive,
	}
}

// NewStoryEngine 用记账型 ModelMover 把场景装配成可跑的真实引擎
// （状态机/单飞/预算/滞回/限速回调全部是生产代码路径）。
func (s *Story) NewStoryEngine() (*Engine, *Directory, *Allocator) {
	dir := NewDirectory()
	for _, seg := range s.Segments {
		_ = dir.Add(seg)
	}
	alloc := NewAllocator(s.DeviceTotal, s.Extents)
	eng := NewEngine(dir, alloc, Config{
		UnitBytes:    s.Config.UnitBytes,
		StartDegree:  s.Config.StartDegree,
		StopDegree:   s.Config.StopDegree,
		BudgetBytes:  s.Config.BudgetBytes,
		PackUnits:    512,
		QuantumBytes: 1 << 20,
		Mover:        &ModelMover{},
	})
	return eng, dir, alloc
}

// Churner 以确定性 LCG 在一个已有引擎上注入后台碎片：
// 每周期随机位置插入若干超短段（在随机空隙的随机偏移处分配，
// 故意把空隙切碎），并删除若干随机段（在打包区/旧布局上挖洞）。
// 用于“碎片边界长期运行”的长稳与竞态测试。
type Churner struct {
	eng            *Engine
	state          uint64
	nextID         atomic.Int64
	AddPerCycle    int
	RemovePerCycle int
}

// NewChurner 建 churner；种子固定保证可复现。
func NewChurner(eng *Engine, addPerCycle, removePerCycle int) *Churner {
	c := &Churner{
		eng: eng, state: 0x9e3779b97f4a7c15,
		AddPerCycle:    addPerCycle,
		RemovePerCycle: removePerCycle,
	}
	c.nextID.Store(1_000_000)
	return c
}

func (c *Churner) nextRand() uint64 {
	// xorshift64*
	x := c.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	c.state = x
	return x * 2685821657736338717
}

// Cycle 实现 RunBoundaryLoop 的 churn 回调。
func (c *Churner) Cycle(_ int) error {
	alloc := c.eng.Allocator()
	dir := c.eng.Directory()
	unit := c.eng.UnitBytes()
	_ = unit

	// 插入短段：取一次空闲表，选一个装得下的空隙与随机偏移
	// （AllocInGap 会把该空隙切成两段，故意制造外部碎片）。
	for k := 0; k < c.AddPerCycle; k++ {
		n := int64(2 + c.nextRand()%5) // 长度 2..6 单位
		gaps := alloc.FreeExtents()
		candidates := make([]int, 0, len(gaps))
		for i, g := range gaps {
			if g.Len >= n+1 {
				candidates = append(candidates, i)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		gi := candidates[int(c.nextRand()%uint64(len(candidates)))]
		g := gaps[gi]
		off := int64(c.nextRand() % uint64(g.Len-n+1))
		loc, err := alloc.AllocInGap(gi, n, off)
		if err != nil {
			continue
		}
		id := c.nextID.Add(1)
		sum := crc32.ChecksumIEEE([]byte(fmt.Sprintf("gofs-churn-%d", id)))
		if err := dir.Add(&Segment{ID: id, Loc: loc, Live: n, Sum: sum, State: SegActive}); err != nil {
			_ = alloc.Free(loc)
		}
	}

	// 删除随机“未打包”段，制造空洞与空闲合并。只删 Packed=false 的段：
	// 已打包段的物理区间是打包游程内的子切片，其回收由引擎在切换排空后
	// 统一处理；churn 直接 Free 子切片会与打包分配记账重叠。
	all := dir.All()
	victims := make([]*Segment, 0, len(all))
	for _, s := range all {
		if !s.Packed {
			victims = append(victims, s)
		}
	}
	for k := 0; k < c.RemovePerCycle && len(victims) > 0; k++ {
		idx := int(c.nextRand() % uint64(len(victims)))
		s := victims[idx]
		victims = append(victims[:idx], victims[idx+1:]...)
		if dir.Remove(s.ID) {
			_ = alloc.Free(s.Loc)
		}
	}
	return nil
}
