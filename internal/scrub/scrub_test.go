package scrub

import (
	"testing"

	"gofs/internal/model"
)

func TestScanMigrate(t *testing.T) {
	bs := []Block{{ID: 1}, {ID: 2, Bad: true}, {ID: 3}}
	if got := Scan(bs); len(got) != 1 || got[0] != 2 {
		t.Fatalf("坏块不对：%v", got)
	}
	if n, err := Migrate(bs, 2, 9); err != nil || n != 1 {
		t.Fatalf("迁移失败：%d %v", n, err)
	}
	if BadRatio(bs) != 0 {
		t.Fatal("迁移后不应有坏块")
	}
	if _, err := Migrate(bs, 1, 1); err != model.ErrBadOption {
		t.Fatal("同号迁移应报错")
	}
}
