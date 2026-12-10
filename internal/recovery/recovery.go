// Package recovery 决定挂载时的日志回放范围。
package recovery

import "gofs/internal/model"

// Record 是一条日志记录。
type Record struct {
	LSN     int
	Block   int
	Applied bool
}

// Plan 是回放计划。
type Plan struct {
	From    int
	To      int
	Replay  int
}

// Build 依据检查点生成计划：只回放检查点之后、尚未应用的记录。
func Build(recs []Record, checkpoint int) (Plan, error) {
	if checkpoint < 0 {
		return Plan{}, model.ErrBadOption
	}
	p := Plan{From: checkpoint, To: checkpoint}
	for _, r := range recs {
		if r.LSN <= checkpoint || r.Applied {
			continue
		}
		if r.LSN > p.To {
			p.To = r.LSN
		}
		p.Replay++
	}
	return p, nil
}

// NeedsFullScan 判断是否需要全量扫描：日志出现倒序或断号。
func NeedsFullScan(recs []Record) bool {
	prev := -1
	for _, r := range recs {
		if prev >= 0 && r.LSN != prev+1 {
			return true
		}
		prev = r.LSN
	}
	return false
}
