package recovery

import "testing"

func TestBuildPlan(t *testing.T) {
	recs := []Record{{LSN: 1}, {LSN: 2, Applied: true}, {LSN: 3}, {LSN: 4}}
	p, err := Build(recs, 1)
	if err != nil {
		t.Fatal(err)
	}
	if p.From != 1 || p.To != 4 || p.Replay != 2 {
		t.Fatalf("计划不对：%+v", p)
	}
	if NeedsFullScan([]Record{{LSN: 1}, {LSN: 3}}) != true {
		t.Fatal("断号应要求全扫")
	}
	if NeedsFullScan([]Record{{LSN: 1}, {LSN: 2}}) {
		t.Fatal("连续不应要求全扫")
	}
}
