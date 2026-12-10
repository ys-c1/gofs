//go:build linux

package xattrverify

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// CurrentRSSBytes 从 /proc/self/status 读取当前常驻内存 VmRSS（字节）。
func CurrentRSSBytes() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

// PeakRSSBytes 返回进程历史峰值常驻内存（rusage Maxrss，Linux 单位 KiB）。
func PeakRSSBytes() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return int64(ru.Maxrss) * 1024
}
