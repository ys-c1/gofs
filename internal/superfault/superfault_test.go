package superfault

import "testing"

func TestClassify(t *testing.T) {
	good := Block{Magic: 0xAB, Version: 2, Total: 100, Free: 50}
	if Classify(good, 0xAB, 3) != OK {
		t.Fatal("应合法")
	}
	bad := good
	bad.Magic = 0
	if Classify(bad, 0xAB, 3) != BadMagic {
		t.Fatal("应判坏魔数")
	}
	ver := good
	ver.Version = 9
	if Classify(ver, 0xAB, 3) != BadVersion {
		t.Fatal("应判版本越界")
	}
	rng := good
	rng.Free = 200
	if Classify(rng, 0xAB, 3) != BadRange {
		t.Fatal("应判范围非法")
	}
	if Name(BadMagic) != "magic" {
		t.Fatalf("名字不对：%s", Name(BadMagic))
	}
}
