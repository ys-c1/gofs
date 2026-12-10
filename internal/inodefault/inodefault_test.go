package inodefault

import "testing"

func TestDrift(t *testing.T) {
	leaky := Node{ID: 1, Refs: 3, Links: 1}
	if !Leak(leaky) || Lost(leaky) {
		t.Fatal("应判泄漏")
	}
	lost := Node{ID: 2, Refs: 1, Links: 3}
	if !Lost(lost) || Leak(lost) {
		t.Fatal("应判丢失")
	}
	if d := Repair(&leaky); d != 2 || leaky.Refs != 1 {
		t.Fatalf("修正量不对：%d %d", d, leaky.Refs)
	}
	if Drift(Node{ID: 3, Refs: 2, Links: 2}) != 0 {
		t.Fatal("一致时偏差应为 0")
	}
}
