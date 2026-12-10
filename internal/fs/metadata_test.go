package fs

import (
	"testing"

	"gofs/internal/block"
)

// TestOrphanAndDanglingRepair：制造孤儿 inode 与悬空目录项并修复。
func TestOrphanAndDanglingRepair(t *testing.T) {
	f := newTestFS(t, 512, 128)
	content, sums := populate(t, f, 12)
	if err := f.Mkdir("/sub"); err != nil {
		t.Fatal(err)
	}
	if err := f.Create("/sub/a"); err != nil {
		t.Fatal(err)
	}
	if err := f.Write("/sub/a", []byte("hello-sub")); err != nil {
		t.Fatal(err)
	}

	// 制造孤儿：直接把 /sub/a 的目录项从父目录中删掉（保留 inode 与数据）。
	f.mu.Lock()
	subID, err := f.resolveLocked("/sub")
	if err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	entries := f.dirCache[subID]
	kept := make([]DirEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name != "a" {
			kept = append(kept, e)
		}
	}
	if err := f.saveDirLocked(subID, kept); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	// 制造悬空项：写入一个指向空闲 inode（99）的目录项。
	rootID := 1
	entries = f.dirCache[rootID]
	entries = append(entries, DirEntry{Inode: 99, Name: "ghost"})
	if err := f.saveDirLocked(rootID, entries); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	f.mu.Unlock()

	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.count(kindOrphanInode) == 0 {
		t.Fatalf("应发现孤儿 inode：%+v", rep.Issues)
	}
	if rep.count(kindDanglingEntry) == 0 {
		t.Fatalf("应发现悬空目录项：%+v", rep.Issues)
	}
	fixed, unresolved, err := f.Repair(rep, true)
	if err != nil || len(unresolved) != 0 {
		t.Fatalf("修复失败：fixed=%d unresolved=%+v err=%v", fixed, unresolved, err)
	}
	r2, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Empty() {
		t.Fatalf("修复后应零差异：%+v", r2.Issues)
	}
	// 其余文件内容与校验和不受影响。
	verifyAllContent(t, f, content, sums)
}

// TestBitmapCorruptionRepair：直接破坏块位图（把一个已占用数据块
// 标记为空闲），扫描应发现并由位图重建修复。
func TestBitmapCorruptionRepair(t *testing.T) {
	f := newTestFS(t, 512, 128)
	content, sums := populate(t, f, 12)

	f.mu.Lock()
	// 找一个已占用数据块，清掉其位图位。
	target := -1
	for b := f.L.FirstData; b < f.dev.LogicalBlocks(); b++ {
		if bmGet(f.blockBM, b) {
			target = b
			break
		}
	}
	if target < 0 {
		f.mu.Unlock()
		t.Fatal("找不到已占用数据块")
	}
	bmSet(f.blockBM, target, false)
	if err := writeBitmap(f.dev, bnoBlockBM, f.blockBM); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	f.mu.Unlock()

	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.count(kindBitmapMismatch) == 0 {
		t.Fatalf("应发现位图不一致：%+v", rep.Issues)
	}
	if _, _, err := f.Repair(rep, true); err != nil {
		t.Fatal(err)
	}
	r2, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Empty() {
		t.Fatalf("位图修复后应零差异：%+v", r2.Issues)
	}
	verifyAllContent(t, f, content, sums)
}

// TestMetadataBlockCorruptionRepair：破坏 inode 表块与目录块的主副本，
// 修复后元数据与文件内容均恢复。
func TestMetadataBlockCorruptionRepair(t *testing.T) {
	logicalBlocks := 384
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, 96)
	if err != nil {
		t.Fatal(err)
	}
	content, sums := populate(t, f, 12)

	// 破坏 inode 表块 3 的主副本。
	if err := dev.Flip(bnoInodeT, 0, 100); err != nil {
		t.Fatal(err)
	}
	// 破坏一个目录数据块的主副本。
	f.mu.RLock()
	dirBlocks := pickAllocatedBlocks(f, 1)
	f.mu.RUnlock()
	if len(dirBlocks) != 1 {
		t.Fatal("找不到目录/数据块")
	}
	if err := dev.Flip(dirBlocks[0], 0, 200); err != nil {
		t.Fatal(err)
	}

	rep, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Empty() {
		t.Fatal("应发现元数据块损坏")
	}
	_, unresolved, err := f.Repair(rep, true)
	if err != nil || len(unresolved) != 0 {
		t.Fatalf("元数据修复失败：%+v %v", unresolved, err)
	}
	r2, err := f.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Empty() {
		t.Fatalf("元数据修复后应零差异：%+v", r2.Issues)
	}
	// 重新挂载验证元数据确实从修复后的磁盘重建。
	f2, err := Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	verifyAllContent(t, f2, content, sums)
}

// TestPersistenceAcrossReopen：关闭重开后数据与校验和完全一致。
func TestPersistenceAcrossReopen(t *testing.T) {
	logicalBlocks := 384
	raw := block.NewRawMem(2*logicalBlocks, BlockSize)
	dev := block.NewMirror(raw, logicalBlocks)
	f, err := Format(dev, 96)
	if err != nil {
		t.Fatal(err)
	}
	content, sums := populate(t, f, 16)

	f2, err := Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	verifyAllContent(t, f2, content, sums)
	names, err := f2.List("/data")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 16 {
		t.Fatalf("重开后目录项数不对：%d", len(names))
	}
	rep, err := f2.Scan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Empty() {
		t.Fatalf("重开后应零差异：%+v", rep.Issues)
	}
}
