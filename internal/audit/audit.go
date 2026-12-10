// Package audit 记录元数据变更并做一致性核对。
package audit

// Op 是一次变更。
type Op struct {
	Inode int
	Kind  string
	Seq   int
}

// Log 是变更日志。
type Log struct {
	ops []Op
}

// Append 追加，序号必须递增。
func (l *Log) Append(o Op) bool {
	if o.Inode < 0 || o.Seq <= 0 {
		return false
	}
	if n := len(l.ops); n > 0 && o.Seq <= l.ops[n-1].Seq {
		return false
	}
	l.ops = append(l.ops, o)
	return true
}

// Gaps 返回序号断点数量。
func (l *Log) Gaps() int {
	n := 0
	for i := 1; i < len(l.ops); i++ {
		if l.ops[i].Seq != l.ops[i-1].Seq+1 {
			n++
		}
	}
	return n
}

// Count 返回某个 inode 的变更次数。
func (l *Log) Count(inode int) int {
	n := 0
	for _, o := range l.ops {
		if o.Inode == inode {
			n++
		}
	}
	return n
}
