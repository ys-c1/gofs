package defrag

import "testing"

func TestCandidate(t *testing.T) {
	es := []Extent{{Start: 0, Len: 100}, {Start: 200, Len: 5}, {Start: 300, Len: 8}, {Start: 400, Len: 100}}
	if i, ok := Candidate(es, 10); !ok || i != 1 {
		t.Fatalf("应选最短的中间段：%d %v", i, ok)
	}
	if _, ok := Candidate(es, 0); ok {
		t.Fatal("阈值非法应返回 false")
	}
	if f := Fragmentation(es); f <= 0 || f >= 1 {
		t.Fatalf("碎片度应在 0 到 1 之间：%v", f)
	}
	if Moved(es, 1) != 1 {
		t.Fatal("应减少 1 个区间")
	}
	if Moved(es, 0) != 0 {
		t.Fatal("首段不可搬迁")
	}
}
