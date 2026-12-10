package defrag

import (
	"sort"

	"gofs/internal/model"
)

// Action 是边界控制器对当前碎片度的判定。
type Action int

const (
	// ActionSkip 处于滞回带内，本轮不整理（避免在阈值边界抖动）。
	ActionSkip Action = iota
	// ActionRun 达到启动线，执行一轮整理。
	ActionRun
)

// Hysteresis 实现启动/停止双阈值滞回：
//
//	degree >= StartDegree（题面 0.08）才启动；
//	一轮整理以 Degree <= StopDegree（题面要求 <0.05，取 0.045 留余量）结束；
//	(Stop, Start) 区间内不触发，因此在碎片边界附近长期 churn 也不会反复空转。
type Hysteresis struct {
	StartDegree float64
	StopDegree  float64
}

// DefaultHysteresis 返回题面阈值对应的滞回控制器。
func DefaultHysteresis() Hysteresis {
	return Hysteresis{StartDegree: 0.08, StopDegree: 0.045}
}

// Evaluate 判定当前碎片度应执行还是跳过。
func (h Hysteresis) Evaluate(degree float64) Action {
	if h.StartDegree <= 0 {
		return ActionRun
	}
	if degree >= h.StartDegree {
		return ActionRun
	}
	return ActionSkip
}

// candidate 是一个待整理段及其收益估计。
type candidate struct {
	seg   *Segment
	score float64 // 单位搬迁带来的游程数下降估计，越大越优先
}

// planBatch 选出下一个打包批次：只选尚未被整理过、且未标记 Packed
// 的段，按“短段优先”（每单位搬迁能合并掉更多独立游程）排序，累积到
// 约 PackUnits 个有效单位成一批；同时受本轮剩余字节预算与当前最大
// 空闲游程 maxPackLen 的硬约束（目的区必须能一次分配出来）。
//
// 返回批次（顺序即搬迁顺序）与批次目的区所需长度（= 批内有效单位之和）。
func (e *Engine) planBatch(done map[int64]struct{}, movedUnits, budgetUnits, maxPackLen int64) ([]*Segment, int64, error) {
	all := e.dir.All()
	cands := make([]candidate, 0, len(all))
	for _, s := range all {
		if s.State == SegMoving {
			continue
		}
		if _, ok := done[s.ID]; ok {
			continue
		}
		if s.Packed {
			continue
		}
		if s.Live <= 0 {
			continue
		}
		// 收益口径：越短的独立段，搬迁并入打包游程后减少的游程数越多。
		score := 1.0 / float64(s.Live)
		cands = append(cands, candidate{seg: s, score: score})
	}
	if len(cands) == 0 {
		return nil, 0, ErrNoBenefit
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].seg.Live != cands[j].seg.Live {
			return cands[i].seg.Live < cands[j].seg.Live
		}
		return cands[i].seg.ID < cands[j].seg.ID
	})

	remaining := budgetUnits - movedUnits
	if remaining <= 0 {
		return nil, 0, ErrBudgetExceeded
	}
	packTarget := e.cfg.PackUnits
	if packTarget <= 0 {
		packTarget = 256
	}
	if maxPackLen <= 0 {
		maxPackLen = 1<<62 - 1
	}

	batch := make([]*Segment, 0)
	var packLen int64
	budgetLeft := remaining
	for _, c := range cands {
		if len(batch) == 0 {
			// 最短的候选都超预算或放不下最大空闲游程：本批无法启动。
			if c.seg.Live > budgetLeft {
				return nil, 0, ErrBudgetExceeded
			}
			if c.seg.Live > maxPackLen {
				return nil, 0, model.ErrNoSpace
			}
		} else {
			if packLen >= packTarget {
				break // 达到软目标，成批
			}
			if packLen+c.seg.Live > maxPackLen {
				break // 再装就超出可用空闲游程，先执行本批
			}
			if c.seg.Live > budgetLeft-packLen {
				break // 再装会突破本轮字节预算，先执行本批
			}
		}
		batch = append(batch, c.seg)
		packLen += c.seg.Live
	}
	if len(batch) == 0 {
		return nil, 0, ErrNoBenefit
	}
	return batch, packLen, nil
}
