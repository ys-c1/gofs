package main

import (
	"fmt"
	"os"

	"gofs/internal/block"
	"gofs/internal/fs"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gofs demo")
		os.Exit(2)
	}
	// 256 个物理块（128 个逻辑块 × 双副本），每块 4KiB，64 个 inode。
	raw := block.NewRawMem(256, fs.BlockSize)
	dev := block.NewMirror(raw, 128)
	f, err := fs.Format(dev, 64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "format:", err)
		os.Exit(1)
	}
	if err := f.Mkdir("/etc"); err != nil {
		fmt.Fprintln(os.Stderr, "mkdir:", err)
		os.Exit(1)
	}
	if err := f.Create("/etc/hosts"); err != nil {
		fmt.Fprintln(os.Stderr, "create:", err)
		os.Exit(1)
	}
	data := []byte("127.0.0.1 localhost\n")
	if err := f.Write("/etc/hosts", data); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
	got, err := f.Read("/etc/hosts")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read:", err)
		os.Exit(1)
	}
	fmt.Printf("read /etc/hosts: %q\n", got)

	// 重新挂载：缓存全部从磁盘重建。
	f2, err := fs.Open(dev)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	rep, err := f2.Scan(false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scan:", err)
		os.Exit(1)
	}
	fmt.Println("fsck issues after remount:", len(rep.Issues))
}
