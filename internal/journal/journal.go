// Package journal 实现并发安全的 redo 日志与检查点。
//
// 日志区分“未提交”与“已提交待回放”两个阶段：Begin 进入未提交
// 批次，Commit 原子地把整批转为已提交；只有已提交记录允许
// Checkpoint 回放到设备。Checkpoint 成功后日志切片被置空，
// 长期运行不会堆积内存。
package journal

import (
	"sync"

	"gofs/internal/model"
)

// Op 是一条 redo 记录。
type Op struct {
	Block int
	Data  []byte
}

// Journal 是日志。
type Journal struct {
	mu          sync.Mutex
	uncommitted []Op
	committed   []Op
	commits     int
}

// Begin 向当前未提交批次追加一条记录。
func (j *Journal) Begin(block int, data []byte) error {
	if block < 0 || len(data) == 0 {
		return model.ErrBadOption
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.uncommitted = append(j.uncommitted, Op{Block: block, Data: append([]byte(nil), data...)})
	return nil
}

// Commit 原子提交当前批次，返回提交条数。
func (j *Journal) Commit() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := len(j.uncommitted)
	if n == 0 {
		return 0
	}
	j.committed = append(j.committed, j.uncommitted...)
	j.uncommitted = nil
	j.commits++
	return n
}

// Rollback 丢弃当前未提交批次。
func (j *Journal) Rollback() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := len(j.uncommitted)
	j.uncommitted = nil
	return n
}

// Checkpoint 把已提交记录按顺序回放到设备后清空日志，
// 回放失败时保留剩余记录以便重试，绝不丢已提交数据。
func (j *Journal) Checkpoint(dev interface {
	Write(int, []byte) error
}) (int, error) {
	j.mu.Lock()
	pending := j.committed
	j.mu.Unlock()

	done := 0
	for _, op := range pending {
		if err := dev.Write(op.Block, op.Data); err != nil {
			j.mu.Lock()
			j.committed = pending[done:]
			j.mu.Unlock()
			return done, err
		}
		done++
	}
	j.mu.Lock()
	j.committed = nil
	j.mu.Unlock()
	return done, nil
}

// Pending 返回已提交待回放条数。
func (j *Journal) Pending() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.committed)
}

// Uncommitted 返回当前批次未提交条数。
func (j *Journal) Uncommitted() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.uncommitted)
}

// Commits 返回提交次数。
func (j *Journal) Commits() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.commits
}
