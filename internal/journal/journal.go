// Package journal 实现 redo 日志与检查点。
package journal

import "gofs/internal/model"

// Op 是一条 redo 记录。
type Op struct {
	Block int
	Data  []byte
}

// Journal 是日志。
type Journal struct {
	ops     []Op
	commits int
}

// Begin 追加一条记录。
func (j *Journal) Begin(block int, data []byte) error {
	if block < 0 || len(data) == 0 {
		return model.ErrBadOption
	}
	j.ops = append(j.ops, Op{Block: block, Data: append([]byte(nil), data...)})
	return nil
}

// Commit 提交当前批次，返回提交条数。
func (j *Journal) Commit() int {
	n := len(j.ops)
	j.commits++
	return n
}

// Checkpoint 把已提交记录回放到设备后清空日志。
func (j *Journal) Checkpoint(dev interface {
	Write(int, []byte) error
}) (int, error) {
	for _, op := range j.ops {
		if err := dev.Write(op.Block, op.Data); err != nil {
			return 0, err
		}
	}
	n := len(j.ops)
	j.ops = nil
	return n, nil
}

// Pending 返回未回放条数。
func (j *Journal) Pending() int { return len(j.ops) }

// Commits 返回提交次数。
func (j *Journal) Commits() int { return j.commits }
