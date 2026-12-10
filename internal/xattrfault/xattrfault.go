// Package xattrfault 注入属性超限静默丢弃。
package xattrfault

// Set 写属性，超出上限时按模式处理：true 表示静默丢弃。
func Set(attrs map[string]string, key, val string, max int, silent bool) (bool, bool) {
	if key == "" {
		return false, false
	}
	if max > 0 && len(attrs) >= max {
		if _, exists := attrs[key]; !exists {
			return false, !silent
		}
	}
	attrs[key] = val
	return true, false
}

// DropCount 统计返回成功但实际未写入的次数。
func DropCount(log []struct {
	OK    bool
	Stored bool
}) int {
	n := 0
	for _, l := range log {
		if l.OK && !l.Stored {
			n++
		}
	}
	return n
}
