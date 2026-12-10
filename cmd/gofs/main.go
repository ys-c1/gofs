// Command gofs 是 gofs 文件系统骨架的演示与验收入口。
//
// 子命令：
//
//	gofs demo     运行块设备/inode 冒烟，然后执行 inode 并发泄漏修复的
//	              完整验收（10000 并发建删、失败率、p99 时延、重启
//	              对账、长期浸泡）；任一硬指标不达标以非零码退出。
//	gofs accept   同 demo（显式别名）。
//	gofs smoke    只跑最初的块设备与 inode 表冒烟。
package main

import (
	"fmt"
	"os"

	"gofs/internal/block"
	"gofs/internal/inode"
)

func main() {
	cmd := "demo"
	if len(os.Args) >= 2 {
		cmd = os.Args[1]
	}

	switch cmd {
	case "demo", "accept":
		smoke()
		report := inode.RunAcceptance(inode.DefaultAcceptOptions())
		fmt.Println()
		fmt.Println(report.String())
		if !report.OK {
			os.Exit(1)
		}
	case "smoke":
		smoke()
	default:
		fmt.Fprintln(os.Stderr, "usage: gofs [demo|accept|smoke]")
		os.Exit(2)
	}
}

// smoke 保留骨架最初的块设备读写与 inode 分配演示。
func smoke() {
	dev := block.NewMem(4, 64)
	data := make([]byte, 64)
	copy(data, "hello")
	_ = dev.Write(0, data)
	got, err := dev.Read(0)
	fmt.Println("read", string(got[:5]), err)

	tab := inode.NewTable(8)
	id, _ := tab.Alloc()
	fmt.Println("inode", id, "used", tab.Used(), "available", tab.Available())
}
