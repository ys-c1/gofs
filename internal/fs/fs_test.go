package fs

import (
	"testing"

	"gofs/internal/block"
)

func newTestFS(t *testing.T, logicalBlocks, inodes int) *FS {
	t.Helper()
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, inodes)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	return f
}

func TestDebugScan(t *testing.T) {
	f := newTestFS(t, 128, 64)
	if err := f.Mkdir("/etc"); err != nil {
		t.Fatal(err)
	}
	if err := f.Create("/etc/hosts"); err != nil {
		t.Fatal(err)
	}
	if err := f.Write("/etc/hosts", []byte("127.0.0.1 localhost\n")); err != nil {
		t.Fatal(err)
	}
	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, is := range rep.Issues {
		t.Logf("issue: %+v", is)
	}
	if !rep.Empty() {
		t.Fatalf("干净文件系统不应有 issue：%+v", rep.Issues)
	}
}
