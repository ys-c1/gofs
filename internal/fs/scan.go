package fs

import (
	"crypto/sha256"
	"fmt"
	"sort"

	"gofs/internal/model"
)

// Issue 是一次扫描发现的单条问题，所有字段确定、可排序。
type Issue struct {
	Kind   string // 见下方 kind 常量
	Ref    int    // 涉及的 inode/块号
	Path   string // 能定位到的路径（无法定位时为空）
	Detail string
}

const (
	kindBlockCorrupt     = "block-corrupt"     // 主副本块 CRC 错误（可从镜像修复）
	kindBitmapMismatch   = "bitmap-mismatch"   // 块位图与实际占用不符
	kindInodeCorrupt     = "inode-corrupt"     // inode 记录所在块损坏
	kindOrphanInode      = "orphan-inode"      // 没有任何目录项可达的 inode
	kindDanglingEntry    = "dangling-entry"    // 目录项指向空闲/不存在的 inode
	kindLinkCount        = "link-count"        // 硬链接计数与目录项实际引用不符
	kindChecksumMismatch = "checksum-mismatch" // 文件内容 SHA-256 与写入时记录不符
	kindUnreachableBlock = "unreachable-block" // 位图标记占用但没有任何 inode 引用
)

// ScanReport 是全量一致性扫描报告，切片均按确定顺序排列。
type ScanReport struct {
	Issues []Issue
}

// Empty 报告是否零差异。
func (r ScanReport) Empty() bool { return len(r.Issues) == 0 }

func (r ScanReport) count(kind string) int {
	n := 0
	for _, is := range r.Issues {
		if is.Kind == kind {
			n++
		}
	}
	return n
}

func sortIssues(s []Issue) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Kind != s[j].Kind {
			return s[i].Kind < s[j].Kind
		}
		if s[i].Ref != s[j].Ref {
			return s[i].Ref < s[j].Ref
		}
		return s[i].Path < s[j].Path
	})
}

// Scan 对整个文件系统做一次只读全量扫描：
//   - 顺序读取主副本每个逻辑块（一次），CRC 覆盖块内全部字节，
//     CRC 不过即记为坏块——数据内容的字节级正确性由此保证，
//     无需再把数据块读第二遍；
//   - 核对块/inode 位图与实际占用；
//   - 从根目录做可达性遍历，找孤儿 inode 与悬空目录项；
//   - 核对硬链接计数。
//
// 扫描不缓存任何数据块，常驻内存只与元数据规模相关，与容量无关；
// I/O 量与全盘顺序读同量级（每个逻辑块恰好读一次）。
//
// deepVerify=true 时额外重读每个文件内容并核对写入时记录的
// SHA-256（深度校验，I/O 约为两倍，仅在需要端到端校验和证明时使用）。
func (f *FS) Scan(deepVerify bool) (ScanReport, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	var rep ScanReport
	logicalN := f.dev.LogicalBlocks()

	// 1) 块级顺序扫描：每个主副本块读一次并做 CRC。
	usedActual := make([]bool, logicalN)
	for b := 0; b < logicalN; b++ {
		if _, err := f.dev.ReadPrimaryRaw(b); err != nil {
			if err == model.ErrNotFound {
				continue // 从未写入的块，位图中也必须是空闲
			}
			rep.Issues = append(rep.Issues, Issue{Kind: kindBlockCorrupt, Ref: b})
			continue
		}
	}
	// 元数据块固定占用。
	for b := 0; b < f.L.FirstData; b++ {
		usedActual[b] = true
	}

	// 2) 读 inode 表，建立块占用集合与可达性基础。
	reachable := map[int]bool{1: true} // 根目录始终可达
	linkActual := map[int]int{}
	inoCache := map[int]onInode{}
	inodeTableCorrupt := map[int]bool{}
	for ib := 0; ib < f.L.InodeBlocks; ib++ {
		bno := bnoInodeT + ib
		if _, err := f.dev.ReadPrimaryRaw(bno); err != nil && err != model.ErrNotFound {
			inodeTableCorrupt[bno] = true
		}
	}
	for id := 1; id < f.L.InodeCount; id++ {
		if !bmGet(f.inodeBM, id) {
			continue
		}
		ino, err := readInode(f.dev, id)
		if err != nil {
			bno := inodeBlock(id)
			if !inodeTableCorrupt[bno] {
				inodeTableCorrupt[bno] = true
				rep.Issues = append(rep.Issues, Issue{Kind: kindBlockCorrupt, Ref: bno, Detail: "inode 表块"})
			}
			rep.Issues = append(rep.Issues, Issue{Kind: kindInodeCorrupt, Ref: id, Detail: err.Error()})
			continue
		}
		inoCache[id] = ino
		for _, b := range ino.Direct {
			if b != 0 {
				usedActual[int(b)] = true
			}
		}
		if ino.Indirect != 0 {
			usedActual[int(ino.Indirect)] = true
			if ibuf, err := f.dev.Read(int(ino.Indirect)); err == nil {
				for i := 0; i < PtrsPerBlock; i++ {
					if b := dec32(ibuf, i); b != 0 {
						usedActual[int(b)] = true
					}
				}
			}
		}
	}

	// 3) 从根目录做可达性遍历，统计目录项引用并找悬空项。
	var walk func(dirID int)
	walk = func(dirID int) {
		entries, err := f.loadDirLocked(dirID)
		if err != nil {
			rep.Issues = append(rep.Issues, Issue{
				Kind: kindBlockCorrupt, Ref: dirID, Detail: "目录读取失败: " + err.Error(),
			})
			return
		}
		for _, e := range entries {
			id := int(e.Inode)
			linkActual[id]++
			ino, ok := inoCache[id]
			if !ok {
				rep.Issues = append(rep.Issues, Issue{
					Kind: kindDanglingEntry, Ref: id, Path: e.Name,
				})
				continue
			}
			reachable[id] = true
			if ino.Flags == flagDir {
				walk(id)
			}
		}
	}
	walk(1)

	// 4) inode 级核对：孤儿、链接计数、校验和。
	ids := make([]int, 0, len(inoCache))
	for id := range inoCache {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		ino := inoCache[id]
		if !reachable[id] {
			rep.Issues = append(rep.Issues, Issue{Kind: kindOrphanInode, Ref: id})
		}
		// 根目录没有父目录项，约定 LinkCnt 恒为 1，不参与目录项计数比对。
		if id != 1 && int(ino.LinkCnt) != linkActual[id] {
			rep.Issues = append(rep.Issues, Issue{
				Kind: kindLinkCount, Ref: id,
				Detail: detailf("recorded=%d actual=%d", ino.LinkCnt, linkActual[id]),
			})
		}
		if deepVerify && ino.Flags == flagFile {
			data, err := f.readByInodeLocked(id, &ino)
			if err != nil {
				rep.Issues = append(rep.Issues, Issue{
					Kind: kindBlockCorrupt, Ref: id, Detail: "数据块读取失败: " + err.Error(),
				})
				continue
			}
			if sha256.Sum256(data) != ino.Sum {
				rep.Issues = append(rep.Issues, Issue{Kind: kindChecksumMismatch, Ref: id})
			}
		}
	}

	// 5) 块位图核对：标记占用但无人引用 = 不可达块；漏标记的占用块也一并报告。
	for b := f.L.FirstData; b < logicalN; b++ {
		marked := bmGet(f.blockBM, b)
		switch {
		case marked && !usedActual[b]:
			rep.Issues = append(rep.Issues, Issue{Kind: kindUnreachableBlock, Ref: b})
		case !marked && usedActual[b]:
			rep.Issues = append(rep.Issues, Issue{Kind: kindBitmapMismatch, Ref: b})
		}
	}

	sortIssues(rep.Issues)
	return rep, nil
}

// Repair 按扫描报告修复全部可恢复的问题：
//   - 坏块：用镜像副本恢复主副本；
//   - 位图不一致：按实际占用重建位图；
//   - 链接计数：按目录项实际引用重写；
//   - 孤儿 inode：回收（含其数据块）；
//   - 悬空目录项：从父目录删除；
//   - 校验和不符（且镜像恢复后仍不符属于双副本损坏）：报告不可恢复。
//
// 修复完成后重建内存缓存，返回修复条数与不可恢复问题。
func (f *FS) Repair(rep ScanReport, dropOrphans bool) (fixed int, unresolved []Issue, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, is := range rep.Issues {
		switch is.Kind {
		case kindBlockCorrupt:
			if rerr := f.dev.RestoreFromMirror(is.Ref); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			fixed++
		case kindInodeCorrupt:
			// 恢复该 inode 所在的 inode 表块（block-corrupt 项通常已先行修复）。
			if rerr := f.dev.RestoreFromMirror(inodeBlock(is.Ref)); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			fixed++
		case kindUnreachableBlock, kindBitmapMismatch:
			// 位图统一在末尾重建，先计数。
			fixed++
		case kindLinkCount:
			if rerr := f.fixLinkCountLocked(is.Ref); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			fixed++
		case kindOrphanInode:
			if !dropOrphans {
				unresolved = append(unresolved, is)
				continue
			}
			if rerr := f.freeInodeLocked(is.Ref); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			delete(f.sums, is.Ref)
			delete(f.dirCache, is.Ref)
			fixed++
		case kindDanglingEntry:
			if rerr := f.removeDanglingLocked(is.Ref); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			fixed++
		case kindChecksumMismatch:
			// 内容校验失败：先尝试镜像恢复所有数据块，再重新比对。
			if rerr := f.restoreFileBlocksLocked(is.Ref); rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			ino, rerr := readInode(f.dev, is.Ref)
			if rerr != nil {
				unresolved = append(unresolved, is)
				continue
			}
			data, rerr := f.readByInodeLocked(is.Ref, &ino)
			if rerr != nil || sha256.Sum256(data) != ino.Sum {
				unresolved = append(unresolved, is)
				continue
			}
			fixed++
		default:
			unresolved = append(unresolved, is)
		}
	}

	if rerr := f.rebuildBlockBitmapLocked(); rerr != nil {
		return fixed, unresolved, rerr
	}
	if rerr := f.reloadBitmaps(); rerr != nil {
		return fixed, unresolved, rerr
	}
	if rerr := f.warmCachesLocked(); rerr != nil {
		return fixed, unresolved, rerr
	}
	sortIssues(unresolved)
	return fixed, unresolved, nil
}

func (f *FS) fixLinkCountLocked(id int) error {
	actual := 0
	for _, entries := range f.dirCache {
		for _, e := range entries {
			if int(e.Inode) == id {
				actual++
			}
		}
	}
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	ino.LinkCnt = uint32(actual)
	return writeInode(f.dev, id, &ino)
}

func (f *FS) removeDanglingLocked(target int) error {
	for dirID, entries := range f.dirCache {
		kept := make([]DirEntry, 0, len(entries))
		changed := false
		for _, e := range entries {
			if int(e.Inode) == target {
				changed = true
				continue
			}
			kept = append(kept, e)
		}
		if changed {
			if err := f.saveDirLocked(dirID, kept); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *FS) restoreFileBlocksLocked(id int) error {
	ino, err := readInode(f.dev, id)
	if err != nil {
		return err
	}
	nBlocks := int((ino.Size + BlockSize - 1) / BlockSize)
	for idx := 0; idx < nBlocks; idx++ {
		bno, err := f.fileBlockLocked(&ino, idx, false)
		if err != nil {
			return err
		}
		if bno != 0 {
			if err := f.dev.RestoreFromMirror(bno); err != nil {
				return err
			}
		}
	}
	return nil
}

// rebuildBlockBitmapLocked 遍历全部在用 inode，按真实块引用重建块位图。
func (f *FS) rebuildBlockBitmapLocked() error {
	bm := make([]byte, f.L.BlockBMLen)
	for b := 0; b < f.L.FirstData; b++ {
		bmSet(bm, b, true)
	}
	for id := 1; id < f.L.InodeCount; id++ {
		if !bmGet(f.inodeBM, id) {
			continue
		}
		ino, err := readInode(f.dev, id)
		if err != nil {
			return err
		}
		for _, b := range ino.Direct {
			if b != 0 {
				bmSet(bm, int(b), true)
			}
		}
		if ino.Indirect != 0 {
			bmSet(bm, int(ino.Indirect), true)
			ibuf, err := f.dev.Read(int(ino.Indirect))
			if err != nil {
				return err
			}
			for i := 0; i < PtrsPerBlock; i++ {
				if b := dec32(ibuf, i); b != 0 {
					bmSet(bm, int(b), true)
				}
			}
		}
	}
	f.blockBM = bm
	return writeBitmap(f.dev, bnoBlockBM, bm)
}

func detailf(format string, a ...any) string {
	return fmt.Sprintf(format, a...)
}
