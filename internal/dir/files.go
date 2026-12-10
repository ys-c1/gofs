package dir

import (
	"sync"
	"sync/atomic"

	"gofs/internal/model"
)

// Files 把目录表与文件内容绑成一个最小的并发文件模型，用来端到端保证
// 题目要求的“同名创建后名字与内容一致”：
//
//   - CreateFile 先分配全局唯一 inode 并暂存内容，再以独占方式在目录表中
//     建名。建名成功后，名字 -> inode -> 内容的配对对所有读者可见；
//   - 同名并发创建时目录表保证恰有一个赢家，输家收到 model.ErrExist，
//     其暂存内容立即删除、不可通过任何名字读到；
//   - ReadFile 经名字解析 inode，再取出与该 inode 配对的内容副本，
//     因此不会出现“名字是赢家、内容却是输家”的互相覆盖。
//
// 该类型本身并发安全；目录命名的原子性由 Table 的 per-directory 锁保证，
// 内容表由 Files 自己的 RWMutex 保护。
type Files struct {
	dir *Table

	dataMu sync.RWMutex
	data   map[int][]byte

	// nextInode 从 1 开始分配；0 保留给根目录。
	nextInode atomic.Int64
}

// NewFiles 建一个空的并发文件模型（根目录 inode 0 已存在）。
func NewFiles() *Files {
	f := &Files{
		dir:  New(),
		data: make(map[int][]byte),
	}
	f.nextInode.Store(1)
	return f
}

// Table 返回底层目录表，便于做条目快照、冲突审计与计数对账。
func (f *Files) Table() *Table { return f.dir }

// CreateFile 以独占方式创建文件并写入完整内容，返回名字绑定的 inode。
// 同名已存在时返回 0 与 model.ErrExist；父目录不存在时返回
// model.ErrNotFound。content 会被复制，调用方之后修改原切片不影响文件。
func (f *Files) CreateFile(path string, content []byte) (int, error) {
	ino := int(f.nextInode.Add(1))

	buf := make([]byte, len(content))
	copy(buf, content)

	// 内容先挂到私有 inode 上：此时没有任何名字能解析到该 inode。
	f.dataMu.Lock()
	f.data[ino] = buf
	f.dataMu.Unlock()

	if err := f.dir.Create(path, ino); err != nil {
		// 建名失败（绝大多数是同名竞争失败）：回收暂存内容，
		// 保证失败尝试不留下任何可达数据。
		f.dataMu.Lock()
		delete(f.data, ino)
		f.dataMu.Unlock()
		return 0, err
	}
	return ino, nil
}

// ReadFile 按名字读出文件完整内容，同时返回该名字当前绑定的 inode。
// 返回的切片是副本，调用方可自由持有/修改。
func (f *Files) ReadFile(path string) ([]byte, int, error) {
	ino, err := f.dir.Lookup(path)
	if err != nil {
		return nil, 0, err
	}
	f.dataMu.RLock()
	raw, ok := f.data[ino]
	f.dataMu.RUnlock()
	if !ok {
		// 本模型中内容缺失只可能发生在文件已被 UnlinkFile 删除之后。
		return nil, ino, model.ErrNotFound
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, ino, nil
}

// UnlinkFile 删除名字及其内容。语义与 Table.Unlink 一致：名字不存在返回
// model.ErrNotFound；目标是非空目录返回 model.ErrInUse。
func (f *Files) UnlinkFile(path string) error {
	ino, err := f.dir.Lookup(path)
	if err != nil {
		return err
	}
	if err := f.dir.Unlink(path); err != nil {
		return err
	}
	f.dataMu.Lock()
	delete(f.data, ino)
	f.dataMu.Unlock()
	return nil
}

// Len 返回目录项总数（含根），透传 Table.Len。
func (f *Files) Len() int { return f.dir.Len() }
