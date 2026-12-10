package fsync

import "testing"

func TestCoalesce(t *testing.T) {
	reqs := []Req{{Seq: 1, Blocks: 2}, {Seq: 2, Blocks: 3}, {Seq: 4, Blocks: 1}}
	b, total, err := Coalesce(reqs)
	if err != nil {
		t.Fatal(err)
	}
	if b != 2 || total != 6 {
		t.Fatalf("合并结果不对：%d %d", b, total)
	}
	if _, _, err := Coalesce([]Req{{Seq: 2}, {Seq: 2}}); err == nil {
		t.Fatal("乱序应报错")
	}
	if b, total, err := Coalesce(nil); b != 0 || total != 0 || err != nil {
		t.Fatal("空输入应全零")
	}
}
