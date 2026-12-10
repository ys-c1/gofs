//go:build !linux

package defrag

import "runtime"

// PeakRSSBytes 在非 Linux 平台用 runtime 堆系统内存近似峰值。
func PeakRSSBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}

// CurrentRSSBytes 在非 Linux 平台返回当前堆占用。
func CurrentRSSBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}
