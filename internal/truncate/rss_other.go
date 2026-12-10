//go:build !linux

package truncate

// readProcRSS 在非 Linux 平台返回 0，内存闸门改由元数据估算兜底。
func readProcRSS() (hwm, rss uint64) { return 0, 0 }
