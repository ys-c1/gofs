package truncate

import (
	"testing"

	"gofs/internal/model"
)

func TestPlan(t *testing.T) {
	rs, err := Plan(10000, 1000, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Start != 1 || rs[0].Len != 2 {
		t.Fatalf("释放区间不对：%v", rs)
	}
	if Freed(rs) != 2 {
		t.Fatalf("释放块数不对：%d", Freed(rs))
	}
	if rs, _ := Plan(100, 200, 4096); rs != nil {
		t.Fatal("扩大不应释放")
	}
	if _, err := Plan(100, 50, 0); err != model.ErrBadOption {
		t.Fatal("块大小为 0 应报错")
	}
}
