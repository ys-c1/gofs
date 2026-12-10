// Package fsync 做落盘语义与批量合并。
package fsync

// Req 是一次落盘请求。
type Req struct {
	Seq    int
	Blocks int
}

// Coalesce 合并同一批次的请求，返回合并后的批数与总块数。
func Coalesce(reqs []Req) (int, int, error) {
	if len(reqs) == 0 {
		return 0, 0, nil
	}
	batches := 1
	total := 0
	prev := reqs[0].Seq
	for i, r := range reqs {
		if r.Blocks < 0 || r.Seq <= 0 {
			return 0, 0, errBad()
		}
		if i > 0 && r.Seq <= prev {
			return 0, 0, errBad()
		}
		if i > 0 && r.Seq != prev+1 {
			batches++
		}
		total += r.Blocks
		prev = r.Seq
	}
	return batches, total, nil
}

type badErr struct{}

func (badErr) Error() string { return "参数非法" }
func errBad() error          { return badErr{} }
