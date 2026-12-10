//go:build !linux

package xattrverify

import "runtime"

// CurrentRSSBytes 在非 Linux 平台以 Go 存活堆近似当前内存占用。
func CurrentRSSBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

// PeakRSSBytes 在非 Linux 平台以 runtime 向系统申请的堆内存近似峰值。
func PeakRSSBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}
