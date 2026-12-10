package journalfault

import "testing"

func TestBreak(t *testing.T) {
	rs := []Rec{{LSN: 1, OK: true}, {LSN: 2, OK: true}, {LSN: 3, OK: true}}
	if FirstGap(rs) != -1 {
		t.Fatal("连续不应有断号")
	}
	out := Break(rs, 2)
	if FirstGap(out) != 2 {
		t.Fatalf("应在第 3 条发现断号：%d", FirstGap(out))
	}
	if SafeReplay(out) != 2 {
		t.Fatalf("安全回放应为 2：%d", SafeReplay(out))
	}
}
