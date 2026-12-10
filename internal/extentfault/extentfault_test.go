package extentfault

import "testing"

func TestOverlaps(t *testing.T) {
	es := []Extent{{Start: 0, Len: 10}, {Start: 5, Len: 10}, {Start: 50, Len: 5}}
	if Overlaps(es) != 1 {
		t.Fatalf("重叠对数应为 1：%d", Overlaps(es))
	}
	if Cover(es, 100) != 20 {
		t.Fatalf("覆盖块数应为 20：%d", Cover(es, 100))
	}
	if r := HoleRatio(es, 100); r != 0.8 {
		t.Fatalf("空洞比例应为 0.8：%v", r)
	}
}
