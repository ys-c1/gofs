package defrag

import "runtime"

// MemStatsSnapshot 是进程内存快照（跨平台部分）。
type MemStatsSnapshot struct {
	HeapAllocBytes uint64 `json:"heapAllocBytes"`
	HeapSysBytes   uint64 `json:"heapSysBytes"`
	SysBytes       uint64 `json:"sysBytes"`
	NumGoroutine   int    `json:"numGoroutine"`
}

// ReadMemStats 读取 runtime 内存与 goroutine 数。
func ReadMemStats() MemStatsSnapshot {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return MemStatsSnapshot{
		HeapAllocBytes: ms.HeapAlloc,
		HeapSysBytes:   ms.HeapSys,
		SysBytes:       ms.Sys,
		NumGoroutine:   runtime.NumGoroutine(),
	}
}
