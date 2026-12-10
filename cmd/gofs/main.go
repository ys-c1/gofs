package main

import (
	"fmt"
	"os"

	"gofs/internal/block"
	"gofs/internal/inode"
	"gofs/internal/truncate"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gofs <demo|truncate> [truncverify flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "truncate":
		os.Exit(truncate.RunCLI(os.Stdout, os.Args[2:]))
	case "demo":
		runDemo()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q，可用：demo、truncate\n", os.Args[1])
		os.Exit(2)
	}
}

// runDemo 是骨架自带的最小演示：内存块设备读写 + inode 分配。
func runDemo() {
	dev := block.NewMem(4, 64)
	data := make([]byte, 64)
	copy(data, "hello")
	_ = dev.Write(0, data)
	got, err := dev.Read(0)
	fmt.Println("read", string(got[:5]), err)

	tab := inode.NewTable(8)
	id, _ := tab.Alloc()
	fmt.Println("inode", id, "used", tab.Used())
}
