//go:build linux

package truncate

import (
	"os"
	"strconv"
	"strings"
)

// readProcRSS 从 /proc/self/status 读取峰值驻留内存 VmHWM 与当前 VmRSS（字节）。
// 验收用它给出真实进程级内存证据，而不是只估算元数据。
func readProcRSS() (hwm, rss uint64) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmHWM:") && !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		bytes := kb * 1024
		if strings.HasPrefix(line, "VmHWM:") {
			hwm = bytes
		} else {
			rss = bytes
		}
	}
	return hwm, rss
}
