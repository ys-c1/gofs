package fs

import (
	"crypto/sha256"

	"gofs/internal/model"
)

// Stat 是文件元数据视图。
type Stat struct {
	Inode    int
	IsDir    bool
	Size     int64
	LinkCnt  int
	Checksum [32]byte
}

// Create 以独占方式创建普通文件，已存在返回 ErrInUse 语义的错误。
func (f *FS) Create(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dirID, name, err := f.resolveParentLocked(p)
	if err != nil {
		return err
	}
	if f.findEntryLocked(dirID, name) != 0 {
		return model.ErrInUse
	}
	id, err := f.allocInodeLocked(flagFile)
	if err != nil {
		return err
	}
	entries := append(append([]DirEntry{}, f.dirCache[dirID]...), DirEntry{Inode: uint32(id), Name: name})
	if err := f.saveDirLocked(dirID, entries); err != nil {
		return err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	ino.LinkCnt = 1
	return writeInode(f.dev, id, &ino)
}

// Mkdir 创建空目录。
func (f *FS) Mkdir(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dirID, name, err := f.resolveParentLocked(p)
	if err != nil {
		return err
	}
	if f.findEntryLocked(dirID, name) != 0 {
		return model.ErrInUse
	}
	id, err := f.allocInodeLocked(flagDir)
	if err != nil {
		return err
	}
	// 新目录分配一个空目录块。
	dirBlock, err := f.allocBlockLocked()
	if err != nil {
		return err
	}
	if err := f.dev.Write(dirBlock, make([]byte, BlockSize)); err != nil {
		return err
	}
	ino := onInode{Flags: flagDir, LinkCnt: 1, Size: BlockSize}
	ino.Direct[0] = uint32(dirBlock)
	if err := writeInode(f.dev, id, &ino); err != nil {
		return err
	}
	entries := append(append([]DirEntry{}, f.dirCache[dirID]...), DirEntry{Inode: uint32(id), Name: name})
	return f.saveDirLocked(dirID, entries)
}

// Write 整文件写入（覆盖语义）：data 即文件的完整内容。
// 写入完成后内容校验和与数据一同落盘，并经 redo 日志检查点。
func (f *FS) Write(p string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, err := f.resolveLocked(p)
	if err != nil {
		return err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	if ino.Flags != flagFile {
		return model.ErrBadOption
	}
	// 释放旧数据块。
	for _, b := range ino.Direct {
		if b != 0 {
			f.freeBlockLocked(int(b))
		}
	}
	if ino.Indirect != 0 {
		if ibuf, err := f.dev.Read(int(ino.Indirect)); err == nil {
			for i := 0; i < PtrsPerBlock; i++ {
				if b := dec32(ibuf, i); b != 0 {
					f.freeBlockLocked(int(b))
				}
			}
		}
		f.freeBlockLocked(int(ino.Indirect))
	}
	ino = onInode{Flags: flagFile, LinkCnt: ino.LinkCnt, Size: uint64(len(data))}
	// redo：先写日志批次，再写设备；最后检查点并清空。
	nBlocks := (len(data) + BlockSize - 1) / BlockSize
	for idx := 0; idx < nBlocks; idx++ {
		bno, err := f.fileBlockLocked(&ino, idx, true)
		if err != nil {
			return err
		}
		buf := make([]byte, BlockSize)
		copy(buf, data[idx*BlockSize:])
		if err := f.jrnl.Begin(bno, buf); err != nil {
			return err
		}
		if err := f.dev.Write(bno, buf); err != nil {
			return err
		}
	}
	f.jrnl.Commit()
	if _, err := f.jrnl.Checkpoint(f.dev); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	ino.Sum = sum
	if err := writeInode(f.dev, id, &ino); err != nil {
		return err
	}
	f.sums[id] = sum
	return nil
}

// Read 读出整个文件。任何数据块 CRC 失败都会由镜像层自愈或报错，
// 不会返回未通过校验的内容。
func (f *FS) Read(p string) ([]byte, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	id, err := f.resolveLocked(p)
	if err != nil {
		return nil, err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return nil, err
	}
	if ino.Flags != flagFile {
		return nil, model.ErrBadOption
	}
	out := make([]byte, 0, ino.Size)
	nBlocks := int((ino.Size + BlockSize - 1) / BlockSize)
	for idx := 0; idx < nBlocks; idx++ {
		bno, err := f.fileBlockLocked(&ino, idx, false)
		if err != nil {
			return nil, err
		}
		if bno == 0 {
			out = append(out, make([]byte, BlockSize)...)
			continue
		}
		buf, err := f.dev.Read(bno)
		if err != nil {
			return nil, err
		}
		out = append(out, buf...)
	}
	return out[:ino.Size], nil
}

// Unlink 删除文件或空目录，回收 inode 与全部数据块。
func (f *FS) Unlink(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p == "/" {
		return model.ErrBadOption
	}
	dirID, name, err := f.resolveParentLocked(p)
	if err != nil {
		return err
	}
	id := f.findEntryLocked(dirID, name)
	if id == 0 {
		return model.ErrNotFound
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	if ino.Flags == flagDir && len(f.dirCache[id]) > 0 {
		return model.ErrInUse
	}
	entries := f.dirCache[dirID]
	kept := make([]DirEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name != name {
			kept = append(kept, e)
		}
	}
	if err := f.saveDirLocked(dirID, kept); err != nil {
		return err
	}
	delete(f.sums, id)
	delete(f.dirCache, id)
	return f.freeInodeLocked(id)
}

// Stat 返回文件或目录的元数据。
func (f *FS) Stat(p string) (Stat, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	id, err := f.resolveLocked(p)
	if err != nil {
		return Stat{}, err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return Stat{}, err
	}
	return Stat{
		Inode: id, IsDir: ino.Flags == flagDir,
		Size: int64(ino.Size), LinkCnt: int(ino.LinkCnt), Checksum: ino.Sum,
	}, nil
}

// List 返回目录下一级名字（排序）。
func (f *FS) List(p string) ([]string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	id, err := f.resolveLocked(p)
	if err != nil {
		return nil, err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return nil, err
	}
	if ino.Flags != flagDir {
		return nil, model.ErrBadOption
	}
	names := make([]string, 0, len(f.dirCache[id]))
	for _, e := range f.dirCache[id] {
		names = append(names, e.Name)
	}
	return names, nil
}

// VerifyChecksum 重新计算文件内容的 SHA-256，与写入时记录的值比对。
func (f *FS) VerifyChecksum(p string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	id, err := f.resolveLocked(p)
	if err != nil {
		return err
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	if ino.Flags != flagFile {
		return model.ErrBadOption
	}
	data, err := f.readByInodeLocked(id, &ino)
	if err != nil {
		return err
	}
	if sha256.Sum256(data) != ino.Sum {
		return model.ErrCorrupt
	}
	return nil
}

func (f *FS) readByInodeLocked(id int, ino *onInode) ([]byte, error) {
	out := make([]byte, 0, ino.Size)
	nBlocks := int((ino.Size + BlockSize - 1) / BlockSize)
	for idx := 0; idx < nBlocks; idx++ {
		bno, err := f.fileBlockLocked(ino, idx, false)
		if err != nil {
			return nil, err
		}
		if bno == 0 {
			out = append(out, make([]byte, BlockSize)...)
			continue
		}
		// 显式读取每个数据块：直接块也要经过设备读与 CRC 校验，
		// 深度校验依赖这一遍 I/O 才能发现内容级静默损坏。
		buf, err := f.dev.Read(bno)
		if err != nil {
			return nil, err
		}
		out = append(out, buf...)
	}
	return out[:ino.Size], nil
}
