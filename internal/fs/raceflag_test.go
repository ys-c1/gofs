//go:build !race

package fs

// raceEnabled 标识当前测试二进制是否带 -race 插桩。
var raceEnabled = false
