// Package repairfs 做元数据修复与回滚。
package repairfs

import "gofs/internal/model"

// Change 是一次元数据修改。
type Change struct {
	Inode  int
	Before int64
	After  int64
}

// Fix 应用修改并记录回滚信息。
func Fix(changes []Change) ([]Change, error) {
	if len(changes) == 0 {
		return nil, model.ErrBadOption
	}
	undo := make([]Change, 0, len(changes))
	for _, c := range changes {
		if c.Inode < 0 || c.Before < 0 || c.After < 0 {
			return nil, model.ErrBadOption
		}
		undo = append(undo, Change{Inode: c.Inode, Before: c.After, After: c.Before})
	}
	return undo, nil
}

// Rollback 逆序回滚。
func Rollback(undo []Change) []Change {
	out := make([]Change, 0, len(undo))
	for i := len(undo) - 1; i >= 0; i-- {
		out = append(out, undo[i])
	}
	return out
}
