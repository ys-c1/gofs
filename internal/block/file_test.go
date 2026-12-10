package block

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFileDeviceRoundTrip 文件块设备按定长块读写，跨句柄重开后内容保留。
func TestFileDeviceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev.img")
	const blocks, size = 8, 4096
	d, err := NewFile(path, blocks, size)
	if err != nil {
		t.Fatal(err)
	}
	block0 := make([]byte, size)
	for i := range block0 {
		block0[i] = byte(i % 251)
	}
	if err := d.Write(2, block0); err != nil {
		t.Fatal(err)
	}
	if err := d.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := OpenFile(path, blocks, size)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	got, err := d2.Read(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != size {
		t.Fatalf("读回长度 %d", len(got))
	}
	for i := range block0 {
		if got[i] != block0[i] {
			t.Fatalf("块内容在 %d 处不一致", i)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != int64(blocks*size) {
		t.Fatalf("镜像文件大小异常：%v %v", fi.Size(), err)
	}
	if _, err := d2.Read(blocks); err == nil {
		t.Fatal("越界块应报错")
	}
	if err := d2.Write(0, make([]byte, size-1)); err == nil {
		t.Fatal("长度不符的写应报错")
	}
}
