package inode

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"gofs/internal/block"
	"gofs/internal/dir"
	"gofs/internal/model"
)

// StoreBlockSize 是快照落盘使用的逻辑块大小（与块设备约定一致）。
const StoreBlockSize = 4096

// NameEntry 是文件名字 -> inode 的快照项。
type NameEntry struct {
	Path  string
	Inode int
}

// Entry 是对外的目录项快照。
type Entry struct {
	Path  string
	Inode int
}

// FSStats 是文件层的运行计数快照。
type FSStats struct {
	CreateOK      int64 // Create/CreateData 成功次数
	CreateExist   int64 // 因同名已存在而失败的次数
	CreateNoSpace int64 // 因 inode 池耗尽而失败的次数
	CreateOther   int64 // 其他创建失败（参数/存储）次数
	DeleteOK      int64 // Delete 成功次数
	DeleteMissing int64 // 删除不存在路径的次数
	LookupOK      int64 // Lookup/Read 命中次数
	LookupMissing int64 // Lookup/Read 未命中次数
	SaveOK        int64 // 快照成功落盘次数
	SaveFail      int64
}

// FS 是把并发安全的 inode Table 与并发安全的目录表绑在一起的最小文件
// 系统模型，直接对应题目场景：并发创建/删除文件、可用 inode 计数、
// 目录操作延迟、以及重启后按磁盘内容对账。
//
// 原子性与零泄漏保证：CreateData 在同一把 FS 写锁内完成
// “分配 inode -> 暂存内容 -> 目录独占建名”。若建名失败（同名竞争），
// 已分配的 inode 立即 Drop 回池、暂存内容立即删除，失败尝试不留下任何
// 可达 inode/名字；Delete 在同一临界区内完成“摘名 -> 删内容 -> 释放
// inode”，因此每次成功删除恰好回收一个 inode。所有公开方法并发安全。
//
// 命名空间为根目录 "/" 下的扁平文件名（路径形如 "/file-000001"），
// 与“并发创建 10000 个文件”的压测形态一致；多级目录能力由
// internal/dir 的路径模块另行承担。
type FS struct {
	mu   sync.RWMutex
	tab  *Table
	dir  *dir.Table
	data map[int][]byte
	dev  block.Device // nil 表示纯内存实例（不支持 Save）

	// 以下计数器在锁外也会被 Lookup/Read 并发更新，使用原子计数；
	// 其余统计在 f.mu 临界区内以普通字段更新。
	lookupOK      atomic.Int64
	lookupMiss    atomic.Int64
	createOK      atomic.Int64
	createExist   atomic.Int64
	createNoSpace atomic.Int64
	createOther   atomic.Int64
	deleteOK      atomic.Int64
	deleteMissing atomic.Int64
	saveOK        atomic.Int64
	saveFail      atomic.Int64
}

// NewFS 建一个容量为 inodeCount 的纯内存文件系统。
func NewFS(inodeCount int) *FS {
	return &FS{
		tab:  NewTable(inodeCount),
		dir:  dir.New(),
		data: make(map[int][]byte),
	}
}

// SetDevice 绑定持久化块设备（通常在测试/CLI 中构造后调用）。
func (f *FS) SetDevice(dev block.Device) {
	f.mu.Lock()
	f.dev = dev
	f.mu.Unlock()
}

// Device 返回当前绑定的块设备（可能为 nil）。
func (f *FS) Device() block.Device {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.dev
}

// Table 暴露底层 inode 表，便于直接做分配器级审计与状态编码。
func (f *FS) Table() *Table { return f.tab }

// DirTable 暴露底层目录表。
func (f *FS) DirTable() *dir.Table { return f.dir }

// validFilePath 限定为根下的扁平绝对文件名：以 '/' 开头、不是 "/"、
// 基名非空且不含 '/'（即不允许嵌套路径与多余斜杠）。
func validFilePath(p string) bool {
	if len(p) < 2 || p[0] != '/' {
		return false
	}
	base := p[1:]
	if base == "" || containsByte(base, '/') || base == "." || base == ".." {
		return false
	}
	return true
}

func containsByte(s string, b byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return true
		}
	}
	return false
}

// Create 创建空文件并返回其 inode。
func (f *FS) Create(path string) (int, error) {
	return f.CreateData(path, nil)
}

// CreateData 创建文件并写入内容副本，返回名字绑定的 inode。
// 同名已存在返回 model.ErrExist；inode 池满返回 model.ErrNoSpace；
// 参数非法返回 model.ErrBadOption。任何失败都不泄漏 inode。
func (f *FS) CreateData(path string, content []byte) (int, error) {
	if !validFilePath(path) {
		return 0, model.ErrBadOption
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	ino, err := f.tab.Alloc()
	if err != nil {
		f.createNoSpace.Add(1)
		return 0, err
	}
	buf := make([]byte, len(content))
	copy(buf, content)
	f.data[ino] = buf // 空内容也登记，保证 data 与在用 inode 一一对应

	if err := f.dir.Create(path, ino); err != nil {
		// 建名失败：回滚本次分配与暂存数据，杜绝“inode 已占、名字没成”
		// 这类事故中的泄漏路径。
		delete(f.data, ino)
		_ = f.tab.Drop(ino)
		switch err {
		case model.ErrExist:
			f.createExist.Add(1)
		case model.ErrNoSpace:
			f.createNoSpace.Add(1)
		default:
			f.createOther.Add(1)
		}
		return 0, err
	}
	f.createOK.Add(1)
	return ino, nil
}

// Delete 删除文件：摘除目录项、删除内容并释放 inode。名字不存在返回
// model.ErrNotFound。成功后该 inode 回到空闲池，可被后续创建复用。
func (f *FS) Delete(path string) error {
	if !validFilePath(path) {
		return model.ErrBadOption
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	ino, err := f.dir.Lookup(path)
	if err != nil {
		f.deleteMissing.Add(1)
		return err
	}
	if err := f.dir.Unlink(path); err != nil {
		return err
	}
	delete(f.data, ino)
	if err := f.tab.Drop(ino); err != nil {
		// 目录项已摘、内容已删；表状态异常属于内部不变量被破坏，
		// 交由 Audit/测试暴露，而不是静默吞掉。
		return err
	}
	f.deleteOK.Add(1)
	return nil
}

// Lookup 按路径返回 inode。
func (f *FS) Lookup(path string) (int, error) {
	f.mu.RLock()
	ino, err := f.dir.Lookup(path)
	f.mu.RUnlock()
	if err != nil {
		f.lookupMiss.Add(1)
		return 0, err
	}
	f.lookupOK.Add(1)
	return ino, nil
}

// Read 按路径读出文件内容副本。
func (f *FS) Read(path string) ([]byte, error) {
	f.mu.RLock()
	ino, err := f.dir.Lookup(path)
	if err != nil {
		f.mu.RUnlock()
		f.lookupMiss.Add(1)
		return nil, err
	}
	raw, ok := f.data[ino]
	f.mu.RUnlock()
	if !ok {
		f.lookupMiss.Add(1)
		return nil, model.ErrNotFound
	}
	f.lookupOK.Add(1)
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, nil
}

// List 返回全部文件名->inode 快照（不含根），按 Path 排序。
func (f *FS) List() []Entry {
	f.mu.RLock()
	snap := f.dir.Snapshot()
	f.mu.RUnlock()
	out := make([]Entry, 0, len(snap))
	for _, e := range snap {
		if e.Path == "/" {
			continue
		}
		out = append(out, Entry{Path: e.Path, Inode: e.Inode})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// TotalInodes 返回 inode 池总容量。
func (f *FS) TotalInodes() int { return f.tab.Total() }

// UsedInodes 返回在用 inode 数（应等于现存文件数）。
func (f *FS) UsedInodes() int { return f.tab.Used() }

// AvailableInodes 返回可用 inode 数。
func (f *FS) AvailableInodes() int { return f.tab.Available() }

// FileCount 返回当前文件（非根目录项）数。
func (f *FS) FileCount() int { return f.dir.Count() }

// Stats 返回文件层计数快照。
func (f *FS) Stats() FSStats {
	return FSStats{
		CreateOK:      f.createOK.Load(),
		CreateExist:   f.createExist.Load(),
		CreateNoSpace: f.createNoSpace.Load(),
		CreateOther:   f.createOther.Load(),
		DeleteOK:      f.deleteOK.Load(),
		DeleteMissing: f.deleteMissing.Load(),
		LookupOK:      f.lookupOK.Load(),
		LookupMissing: f.lookupMiss.Load(),
		SaveOK:        f.saveOK.Load(),
		SaveFail:      f.saveFail.Load(),
	}
}

// Audit 在静止点端到端核对不变量，返回问题列表；空列表表示：
// inode 表自洽、目录项与在用 inode 一一对应、文件内容表无残留。
func (f *FS) Audit() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var problems []string
	problems = append(problems, f.tab.Audit()...)

	snap := f.dir.Snapshot()
	distinctIno := make(map[int]bool, len(snap))
	files := 0
	for _, e := range snap {
		if e.Path == "/" {
			continue
		}
		files++
		distinctIno[e.Inode] = true
		n, err := f.tab.Get(e.Inode)
		if err != nil {
			problems = append(problems, fmt.Sprintf("目录项 %s 指向不可用 inode", e.Path))
			continue
		}
		if !n.InUse {
			problems = append(problems, fmt.Sprintf("目录项 %s 指向未在用 inode", e.Path))
		}
	}
	if files != f.tab.Used() {
		problems = append(problems, fmt.Sprintf("文件数 %d 与 inode Used=%d 不一致（泄漏/幻影）", files, f.tab.Used()))
	}
	if len(distinctIno) != files {
		problems = append(problems, fmt.Sprintf("目录项引用了重复 inode：%d 个名字对应 %d 个 inode", files, len(distinctIno)))
	}
	if len(f.data) != f.tab.Used() {
		problems = append(problems, fmt.Sprintf("内容表条目 %d 与在用 inode %d 不一致（内容泄漏）", len(f.data), f.tab.Used()))
	}
	for ino := range f.data {
		if _, err := f.tab.Get(ino); err != nil {
			problems = append(problems, fmt.Sprintf("内容表残留已释放 inode %d", ino))
		}
	}
	return problems
}
