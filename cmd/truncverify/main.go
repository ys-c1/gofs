// Command truncverify 跑 8GB→1MB 截断的全部硬性验收闸门并打印报告。
//
//	go run ./cmd/truncverify
//	go run ./cmd/truncverify --out /tmp/truncate.json
//
// 退出码 0 表示回收率、耗时、内存、一致性、边界与并发计数全部达标。
package main

import (
	"os"

	"gofs/internal/truncate"
)

func main() {
	os.Exit(truncate.RunCLI(os.Stdout, os.Args[1:]))
}
