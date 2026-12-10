package main

import (
	"fmt"
	"os"
	"time"

	"gofs/internal/block"
	"gofs/internal/dircache"
	"gofs/internal/inode"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gofs demo|verify")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "demo":
		demo()
	case "verify":
		verify()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		os.Exit(2)
	}
}

func demo() {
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

// verify 用目录项缓存复现并验收“同名新项建立后仍读到旧节点号”的修复：
// 失效后读到新值、错误命中为 0、命中率不低于 0.9、查询均耗不超过 1ms。
func verify() {
	c := dircache.New()
	// 版本 1 填入旧节点号；同名新项建立（版本 2）后失效；迟到的旧版本填充。
	_ = c.Fill("/a", 7, 1)
	c.Invalidate("/a", 2)
	_ = c.Fill("/a", 7, 1)
	staleHits := 0
	if _, ok := c.Lookup("/a"); ok {
		staleHits++
	}
	_ = c.Fill("/a", 99, 2)
	if ino, ok := c.Lookup("/a"); !ok || ino != 99 {
		fmt.Printf("失效后读到旧节点号：%d %v\n", ino, ok)
		os.Exit(1)
	}

	// 稳态：预热全部路径后，读多写少地查询，统计命中率与耗时。
	const paths = 1024
	keys := make([]string, paths)
	for i := 0; i < paths; i++ {
		keys[i] = fmt.Sprintf("/d%d", i)
		_ = c.Fill(keys[i], i, 2)
	}
	const queries = 100000
	start := time.Now()
	for i := 0; i < queries; i++ {
		p := i % paths
		if i%100 == 0 && i != 0 {
			c.Invalidate(keys[p], 3)
			_ = c.Fill(keys[p], p, 3)
		}
		if ino, ok := c.Lookup(keys[p]); ok && ino != p {
			staleHits++
		}
	}
	elapsed := time.Since(start)
	h, m := c.Stats()
	rate := float64(h) / float64(h+m)
	per := elapsed / queries
	fmt.Printf("错误命中=%d 命中率=%.3f 平均查询=%v\n", staleHits, rate, per)
	if staleHits != 0 || rate < 0.9 || per > time.Millisecond {
		os.Exit(1)
	}
}
