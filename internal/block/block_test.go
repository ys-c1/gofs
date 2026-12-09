package block

import "testing"

func TestReadWriteAndCorrupt(t *testing.T) {
	d := NewMem(2, 8)
	buf := make([]byte, 8)
	copy(buf, "abc")
	if err := d.Write(0, buf); err != nil {
		t.Fatal(err)
	}
	got, err := d.Read(0)
	if err != nil || string(got[:3]) != "abc" {
		t.Fatalf("读回不对：%v %v", got, err)
	}
	if err := d.Write(0, []byte("short")); err == nil {
		t.Fatal("长度不符应报错")
	}
	d.data[0][0] ^= 0xff
	if _, err := d.Read(0); err == nil {
		t.Fatal("篡改应被校验发现")
	}
}
