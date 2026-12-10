//go:build !race

package inode

// RaceEnabled 标识当前构建是否带 -race 插桩。插桩会放大约一个数量级的
// 锁/调度噪声，严格的延迟 SLA 只在非 race 构建中断言；正确性压力测试
// 在两种构建下都运行。
const RaceEnabled = false
