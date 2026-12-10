//go:build race

package truncate

// raceEnabled 报告当前测试二进制是否以 -race 构建。
// race 影子内存不计入 Go 堆统计但会抬升进程 RSS，内存闸门在 race 下
// 以引擎元数据 footprint 为准；进程 RSS 闸门由不带 race 的 cmd 验收给出。
const raceEnabled = true
