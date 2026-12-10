// Package journalfault 注入日志断号与回放越界。
package journalfault

// Rec 是一条日志。
type Rec struct {
	LSN int
	OK  bool
}

// Break 把第 idx 条的序号改乱，制造断号。
func Break(rs []Rec, idx int) []Rec {
	out := append([]Rec(nil), rs...)
	if idx <= 0 || idx >= len(out) {
		return out
	}
	out[idx].LSN = out[idx-1].LSN
	return out
}

// FirstGap 返回第一个断号位置，连续返回 -1。
func FirstGap(rs []Rec) int {
	for i := 1; i < len(rs); i++ {
		if rs[i].LSN != rs[i-1].LSN+1 {
			return i
		}
	}
	return -1
}

// SafeReplay 返回断号之前可安全回放的条数。
func SafeReplay(rs []Rec) int {
	i := FirstGap(rs)
	if i < 0 {
		return len(rs)
	}
	return i
}
