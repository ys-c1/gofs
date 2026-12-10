// Command sparsecheck 跑空洞文件空间统计与回收的验收闸门并打印报告。
//
//	go run ./cmd/sparsecheck
//	go run ./cmd/sparsecheck --out /tmp/sparse.json
//
// 退出码 0 表示占用真实、删除后 5 秒内回收、统计 ≤10ms、读一致、
// 0.95 空洞边界长稳、并发删除计数全部达标。
package main

import (
	"os"

	"gofs/internal/sparse"
)

func main() {
	os.Exit(sparse.RunCLI(os.Stdout, os.Args[1:]))
}
