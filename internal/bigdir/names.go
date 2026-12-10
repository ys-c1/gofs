package bigdir

import "strconv"

// formatEntryName 生成定长顺序文件名 item-0000000。
// 手写零填充而不是 fmt.Sprintf，压测里调用上百万次也没有额外反射开销。
func formatEntryName(i int) string {
	const prefix = "item-"
	// 目标规模 50 万，序号固定 7 位十进制；更大的序号自动加宽。
	digits := strconv.Itoa(i)
	if len(digits) >= 7 {
		return prefix + digits
	}
	var b [len(prefix) + 7]byte
	copy(b[:], prefix)
	for k := 0; k < 7-len(digits); k++ {
		b[len(prefix)+k] = '0'
	}
	copy(b[len(prefix)+7-len(digits):], digits)
	return string(b[:])
}
