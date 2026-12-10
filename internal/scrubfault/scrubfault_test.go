package scrubfault

import "testing"

func TestPending(t *testing.T) {
	bs := []Block{{ID: 1, Bad: true}, {ID: 2, Bad: true}, {ID: 3, Bad: true, Migrated: true}}
	if Pending(bs) != 2 {
		t.Fatalf("待迁移应为 2：%d", Pending(bs))
	}
	if n := Migrate(bs, []int{1}); n != 1 {
		t.Fatalf("迁移数不对：%d", n)
	}
	if Pending(bs) != 1 {
		t.Fatalf("迁移后待处理应为 1：%d", Pending(bs))
	}
	if c := Coverage(bs); c < 0.66 || c > 0.67 {
		t.Fatalf("覆盖率应为 0.5：%v", c)
	}
}
