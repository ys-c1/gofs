// Command xattrverify 是扩展属性模块的验收闸门：
// 复现“第 3 个属性静默丢失、计数虚高”的场景，并逐条核对
// 超上限报错、计数一致、1ms 时延、32MB 内存、并发一致与边界长稳。
//
// 用法：
//
//	go run ./cmd/xattrverify                 # 文本报告，全部通过退出码 0
//	go run ./cmd/xattrverify --json=rep.json  # 额外写出 JSON 报告
package main

import (
	"os"

	"gofs/internal/xattrverify"
)

func main() {
	os.Exit(xattrverify.RunCLI(os.Stdout, os.Args[1:]))
}
