package superblock

import (
	"testing"

	"gofs/internal/model"
)

func TestCheck(t *testing.T) {
	good := Block{Magic: 0xAB, BlockSize: 4096, Total: 100, Free: 40}
	if err := Check(good, 0xAB); err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.Magic = 0
	if err := Check(bad, 0xAB); err != model.ErrCorrupt {
		t.Fatal("坏魔数应报错")
	}
	over := good
	over.Free = 200
	if err := Check(over, 0xAB); err != model.ErrCorrupt {
		t.Fatal("空闲超总量应报错")
	}
	if UsedRatio(good) != 0.6 {
		t.Fatalf("已用比例不对：%v", UsedRatio(good))
	}
}
