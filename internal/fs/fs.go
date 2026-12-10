package fs

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"

	"gofs/internal/block"
	"gofs/internal/journal"
	"gofs/internal/model"
)

// blockDevice 是 FS 依赖的块设备能力子集（block.Mirror 满足该接口）。
type blockDevice interface {
	Read(bno int) ([]byte, error)
	Write(bno int, data []byte) error
	ReadPrimaryRaw(bno int) ([]byte, error)
	RestoreFromMirror(bno int) error
	LogicalBlocks() int
}

// FS 是一个建立在镜像块设备上的完整文件系统实例。
//
// 所有元数据操作在写穿（write-through）到两个设备副本的同时，
// 也先经过 redo 日志并在每次操作结束时检查点回放；检查点成功后
// 日志立即清空，因此长时间运行日志不占额外内存。
type FS struct {
	mu      sync.RWMutex
	dev     blockDevice
	mirror  *block.Mirror
	jrnl    *journal.Journal
	L       *layout
	blockBM []byte
	inodeBM []byte
	// dirCache：目录 inode -> 有序目录项（内存缓存，落盘为准）。
	dirCache map[int][]DirEntry
	// sums：文件 inode -> 写入内容的 SHA-256，供 fsck 比对。
	sums map[int][32]byte
}

// Format 在裸镜像设备上建立空文件系统。
func Format(dev *block.Mirror, inodeCount int) (*FS, error) {
	L, err := format(dev, inodeCount)
	if err != nil {
		return nil, err
	}
	f := &FS{
		dev: dev, mirror: dev, jrnl: &journal.Journal{}, L: L,
		dirCache: map[int][]DirEntry{},
		sums:     map[int][32]byte{},
	}
	if err := f.reloadBitmaps(); err != nil {
		return nil, err
	}
	rootEntries, err := f.loadDirLocked(1)
	if err != nil {
		return nil, err
	}
	f.dirCache[1] = rootEntries
	return f, nil
}

// Open 从已格式化的设备挂载文件系统，重建全部内存缓存。
func Open(dev *block.Mirror) (*FS, error) {
	L, err := readLayout(dev)
	if err != nil {
		return nil, err
	}
	f := &FS{
		dev: dev, mirror: dev, jrnl: &journal.Journal{}, L: L,
		dirCache: map[int][]DirEntry{},
		sums:     map[int][32]byte{},
	}
	if err := f.reloadBitmaps(); err != nil {
		return nil, err
	}
	if err := f.warmCachesLocked(); err != nil {
		return nil, err
	}
	return f, nil
}

// Device 暴露底层镜像设备（测试与 fsck 用）。
func (f *FS) Device() *block.Mirror { return f.mirror }

// Mirror 暴露底层镜像设备（故障注入用）。
func (f *FS) Mirror() *block.Mirror { return f.mirror }

func (f *FS) reloadBitmaps() error {
	bbm, err := readBitmap(f.dev, bnoBlockBM, f.L.BlockBMLen)
	if err != nil {
		return err
	}
	ibm, err := readBitmap(f.dev, bnoInodeBM, f.L.InodeBMLen)
	if err != nil {
		return err
	}
	f.blockBM, f.inodeBM = bbm, ibm
	return nil
}

// warmCachesLocked 遍历全部在用 inode，重建目录缓存与校验和索引。
func (f *FS) warmCachesLocked() error {
	f.dirCache = map[int][]DirEntry{}
	f.sums = map[int][32]byte{}
	for id := 1; id < f.L.InodeCount; id++ {
		if !bmGet(f.inodeBM, id) {
			continue
		}
		ino, err := readInode(f.dev, id)
		if err != nil {
			return err
		}
		if ino.Flags == flagDir {
			entries, err := f.loadDirLocked(id)
			if err != nil {
				return err
			}
			f.dirCache[id] = entries
		} else if ino.Flags == flagFile {
			f.sums[id] = ino.Sum
		}
	}
	return nil
}

// ---- 块/Inode 分配 ----

func (f *FS) allocBlockLocked() (int, error) {
	b := allocBlockNow(f.dev, f.blockBM, f.L.FirstData, f.dev.LogicalBlocks())
	if b < 0 {
		return 0, model.ErrNoSpace
	}
	return b, nil
}

func (f *FS) allocInodeLocked(flags uint32) (int, error) {
	for id := 1; id < f.L.InodeCount; id++ {
		if !bmGet(f.inodeBM, id) {
			bmSet(f.inodeBM, id, true)
			if err := writeBitmap(f.dev, bnoInodeBM, f.inodeBM); err != nil {
				return 0, err
			}
			ino := &onInode{Flags: flags, LinkCnt: 0}
			if err := writeInode(f.dev, id, ino); err != nil {
				return 0, err
			}
			return id, nil
		}
	}
	return 0, model.ErrNoSpace
}

func (f *FS) freeInodeLocked(id int) error {
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	for _, b := range ino.Direct {
		if b != 0 {
			f.freeBlockLocked(int(b))
		}
	}
	if ino.Indirect != 0 {
		ibuf, err := f.dev.Read(int(ino.Indirect))
		if err != nil {
			return err
		}
		for i := 0; i < PtrsPerBlock; i++ {
			if b := dec32(ibuf, i); b != 0 {
				f.freeBlockLocked(int(b))
			}
		}
		f.freeBlockLocked(int(ino.Indirect))
	}
	bmSet(f.inodeBM, id, false)
	if err := writeBitmap(f.dev, bnoInodeBM, f.inodeBM); err != nil {
		return err
	}
	return writeInode(f.dev, id, &onInode{})
}

func (f *FS) freeBlockLocked(bno int) {
	bmSet(f.blockBM, bno, false)
	_ = writeBitmap(f.dev, bnoBlockBM, f.blockBM)
}

func dec32(buf []byte, i int) uint32 {
	return uint32(buf[4*i]) | uint32(buf[4*i+1])<<8 |
		uint32(buf[4*i+2])<<16 | uint32(buf[4*i+3])<<24
}

func enc32(buf []byte, i int, v uint32) {
	buf[4*i] = byte(v)
	buf[4*i+1] = byte(v >> 8)
	buf[4*i+2] = byte(v >> 16)
	buf[4*i+3] = byte(v >> 24)
}

// fileBlockLocked 返回文件第 idx 个逻辑块的物理块号，create 时按需分配。
func (f *FS) fileBlockLocked(ino *onInode, idx int, create bool) (int, error) {
	if idx < MaxDirect {
		if ino.Direct[idx] == 0 && create {
			b, err := f.allocBlockLocked()
			if err != nil {
				return 0, err
			}
			ino.Direct[idx] = uint32(b)
		}
		return int(ino.Direct[idx]), nil
	}
	idx -= MaxDirect
	if idx >= PtrsPerBlock {
		return 0, fmt.Errorf("%w: 文件过大", model.ErrBadOption)
	}
	if ino.Indirect == 0 {
		if !create {
			return 0, nil
		}
		b, err := f.allocBlockLocked()
		if err != nil {
			return 0, err
		}
		ino.Indirect = uint32(b)
		if err := f.dev.Write(b, make([]byte, BlockSize)); err != nil {
			return 0, err
		}
	}
	ibuf, err := f.dev.Read(int(ino.Indirect))
	if err != nil {
		return 0, err
	}
	if dec32(ibuf, idx) == 0 && create {
		b, err := f.allocBlockLocked()
		if err != nil {
			return 0, err
		}
		enc32(ibuf, idx, uint32(b))
		if err := f.dev.Write(int(ino.Indirect), ibuf); err != nil {
			return 0, err
		}
	}
	return int(dec32(ibuf, idx)), nil
}

// ---- 路径与目录 ----

func splitPath(p string) []string {
	p = path.Clean(p)
	if p == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	return parts
}

// resolveLocked 沿目录树解析到父目录，返回父 inode 与最后一级名字。
func (f *FS) resolveParentLocked(p string) (int, string, error) {
	parts := splitPath(p)
	if len(parts) == 0 {
		return 0, "", model.ErrBadOption
	}
	dirID := 1
	for _, name := range parts[:len(parts)-1] {
		next := f.findEntryLocked(dirID, name)
		if next == 0 {
			return 0, "", model.ErrNotFound
		}
		ino, err := readInode(f.dev, next)
		if err != nil {
			return 0, "", err
		}
		if ino.Flags != flagDir {
			return 0, "", model.ErrBadOption
		}
		dirID = next
	}
	return dirID, parts[len(parts)-1], nil
}

func (f *FS) resolveLocked(p string) (int, error) {
	if p == "/" {
		return 1, nil
	}
	dirID, name, err := f.resolveParentLocked(p)
	if err != nil {
		return 0, err
	}
	id := f.findEntryLocked(dirID, name)
	if id == 0 {
		return 0, model.ErrNotFound
	}
	return id, nil
}

func (f *FS) findEntryLocked(dirID int, name string) int {
	for _, e := range f.dirCache[dirID] {
		if e.Name == name {
			return int(e.Inode)
		}
	}
	return 0
}

// loadDirLocked 从磁盘读取一个目录的全部目录项。
func (f *FS) loadDirLocked(dirID int) ([]DirEntry, error) {
	ino, err := readInode(f.dev, dirID)
	if err != nil {
		return nil, err
	}
	if ino.Flags != flagDir {
		return nil, model.ErrBadOption
	}
	var entries []DirEntry
	nBlocks := int((ino.Size + BlockSize - 1) / BlockSize)
	for idx := 0; idx < nBlocks; idx++ {
		bno, err := f.fileBlockLocked(&ino, idx, false)
		if err != nil {
			return nil, err
		}
		if bno == 0 {
			continue
		}
		buf, err := f.dev.Read(bno)
		if err != nil {
			return nil, err
		}
		for slot := 0; slot < DirEntriesPerBlock; slot++ {
			raw := buf[slot*DirEntrySize : (slot+1)*DirEntrySize]
			if isZero(raw) {
				continue
			}
			e, err := decodeDirEntry(raw)
			if err != nil {
				return nil, err
			}
			if e.Name != "" {
				entries = append(entries, e)
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

func isZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// saveDirLocked 把目录项写回磁盘（目录块按需要扩展），并刷新缓存。
func (f *FS) saveDirLocked(dirID int, entries []DirEntry) error {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	ino, err := readInode(f.dev, dirID)
	if err != nil {
		return err
	}
	needBlocks := (len(entries) + DirEntriesPerBlock - 1) / DirEntriesPerBlock
	if needBlocks == 0 {
		needBlocks = 1
	}
	for idx := 0; idx < needBlocks; idx++ {
		bno, err := f.fileBlockLocked(&ino, idx, true)
		if err != nil {
			return err
		}
		buf := make([]byte, BlockSize)
		for slot := 0; slot < DirEntriesPerBlock; slot++ {
			k := idx*DirEntriesPerBlock + slot
			if k >= len(entries) {
				break
			}
			copy(buf[slot*DirEntrySize:(slot+1)*DirEntrySize], encodeDirEntry(entries[k]))
		}
		if err := f.dev.Write(bno, buf); err != nil {
			return err
		}
	}
	ino.Size = uint64(needBlocks * BlockSize)
	if err := writeInode(f.dev, dirID, &ino); err != nil {
		return err
	}
	f.dirCache[dirID] = entries
	return nil
}
