// Command dualwrite 是双实例双写迁移的验收与演练工具。
//
// 子命令：
//
//	dualwrite node   --id A --dir DIR --addr 127.0.0.1:PORT
//	    启动一个真实的存储节点进程（kv.Store + TCP RPC），供 verify 用
//	    SIGKILL 强杀/重启演练；
//	dualwrite verify [--quick] [--skip-perf] [--workdir DIR] [--json FILE]
//	    运行完整验收：事故复现、固定方案对照、真实子进程双写切换、
//	    SIGKILL/重启、长稳 soak、性能基准，输出 results.json 与闸门结论；
//	dualwrite bench  只跑单实例 vs 双写的吞吐/读 p99 基准，写 bench.json。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"gofs/internal/dual"
	"gofs/internal/kv"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "node":
		os.Exit(runNode(os.Args[2:]))
	case "verify":
		os.Exit(runVerify(os.Args[2:]))
	case "bench":
		os.Exit(runBench(os.Args[2:]))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: dualwrite <node|verify|bench> [flags]")
	fmt.Fprintln(os.Stderr, "  node   启动 RPC 存储节点")
	fmt.Fprintln(os.Stderr, "  verify 运行迁移验收（默认输出 artifacts/dualwrite-migration/results.json）")
	fmt.Fprintln(os.Stderr, "  bench  运行吞吐与读延迟基准")
}

// runNode 启动真实节点进程，直到收到 SIGINT/SIGTERM。
// 被 SIGKILL 强杀时不会走到清理——正是故障演练需要的语义。
func runNode(args []string) int {
	fs := flag.NewFlagSet("node", flag.ExitOnError)
	id := fs.String("id", "", "节点标识 A/B/old/S/P1/P2")
	dir := fs.String("dir", "", "数据目录")
	addr := fs.String("addr", "127.0.0.1:0", "监听地址")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" || *dir == "" {
		fmt.Fprintln(os.Stderr, "node 需要 --id 与 --dir")
		return 2
	}
	store, err := kv.Open(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "node %s open store: %v\n", *id, err)
		return 1
	}
	srv, err := dual.ListenNode(*id, *addr, store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "node %s listen: %v\n", *id, err)
		_ = store.Close()
		return 1
	}
	fmt.Printf("READY %s %s\n", *id, srv.Addr())
	fmt.Fprintln(os.Stderr, "node", *id, "listening on", srv.Addr())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	fmt.Fprintln(os.Stderr, "node", *id, "shutting down")
	_ = srv.Close()
	_ = store.Close()
	return 0
}
