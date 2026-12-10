package inode

import (
	"encoding/binary"
	"hash/crc32"

	"gofs/internal/block"
	"gofs/internal/dir"
	"gofs/internal/model"
)

// 快照逻辑帧魔数与块设备帧魔数。
var (
	snapMagic  = [8]byte{'G', 'O', 'F', 'S', 'F', 'S', '0', '1'}
	storeMagic = [8]byte{'G', 'O', 'F', 'S', 'S', 'T', '0', '1'}
)

const (
	snapVersion = uint16(1)
	// 块 0 头部布局：magic[8] + version u16 + inodeCount u32 +
	// blobLen u32 + blobCRC u32 = 22 字节，其余填零。
	storeHeaderSize = 22
)

// snapshotBlob 是一次一致快照的逻辑内容。
type snapshotBlob struct {
	inodeCount int
	table      *Table
	entries    []NameEntry
	files      map[int][]byte
}

// encodeSnapshot 把 FS 状态编码为自描述二进制帧：
//
//	magic[8] version u16 inodeCount u32
//	tableLen u32 tableBytes（Table.EncodeState 的 CRC 帧）
//	dirCount u32；每项 pathLen u16 + path + inode u32
//	dataCount u32；每项 inode u32 + dataLen u32 + data
func encodeSnapshot(inodeCount int, tab *Table, entries []NameEntry, files map[int][]byte) []byte {
	tableBytes := tab.EncodeState()

	b := make([]byte, 0, 64+len(tableBytes))
	b = append(b, snapMagic[:]...)
	b = binary.LittleEndian.AppendUint16(b, snapVersion)
	b = binary.LittleEndian.AppendUint32(b, uint32(inodeCount))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(tableBytes)))
	b = append(b, tableBytes...)

	b = binary.LittleEndian.AppendUint32(b, uint32(len(entries)))
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(e.Path)))
		b = append(b, e.Path...)
		b = binary.LittleEndian.AppendUint32(b, uint32(e.Inode))
	}

	b = binary.LittleEndian.AppendUint32(b, uint32(len(files)))
	for ino, data := range files {
		b = binary.LittleEndian.AppendUint32(b, uint32(ino))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
		b = append(b, data...)
	}
	return b
}

// decodeSnapshot 校验并解析快照帧。任何损坏/截断都返回 model.ErrCorrupt。
func decodeSnapshot(b []byte) (*snapshotBlob, error) {
	if len(b) < 8+2+4+4 {
		return nil, model.ErrCorrupt
	}
	if string(b[:8]) != string(snapMagic[:]) {
		return nil, model.ErrCorrupt
	}
	off := 8
	ver := binary.LittleEndian.Uint16(b[off : off+2])
	off += 2
	if ver != snapVersion {
		return nil, model.ErrCorrupt
	}
	inodeCount := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	tableLen := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	if inodeCount <= 0 || tableLen <= 0 || off+tableLen > len(b) {
		return nil, model.ErrCorrupt
	}
	table, err := DecodeState(b[off : off+tableLen])
	if err != nil {
		return nil, err
	}
	off += tableLen

	if off+4 > len(b) {
		return nil, model.ErrCorrupt
	}
	dirCount := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	entries := make([]NameEntry, 0, dirCount)
	for i := 0; i < dirCount; i++ {
		if off+2 > len(b) {
			return nil, model.ErrCorrupt
		}
		pathLen := int(binary.LittleEndian.Uint16(b[off : off+2]))
		off += 2
		if pathLen == 0 || off+pathLen+4 > len(b) {
			return nil, model.ErrCorrupt
		}
		path := string(b[off : off+pathLen])
		off += pathLen
		ino := int(binary.LittleEndian.Uint32(b[off : off+4]))
		off += 4
		entries = append(entries, NameEntry{Path: path, Inode: ino})
	}

	if off+4 > len(b) {
		return nil, model.ErrCorrupt
	}
	dataCount := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	files := make(map[int][]byte, dataCount)
	for i := 0; i < dataCount; i++ {
		if off+8 > len(b) {
			return nil, model.ErrCorrupt
		}
		ino := int(binary.LittleEndian.Uint32(b[off : off+4]))
		dataLen := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if dataLen < 0 || off+dataLen > len(b) {
			return nil, model.ErrCorrupt
		}
		data := append([]byte(nil), b[off:off+dataLen]...)
		off += dataLen
		files[ino] = data
	}
	if off != len(b) {
		return nil, model.ErrCorrupt // 尾部有多余字节，帧不严格
	}
	return &snapshotBlob{inodeCount: inodeCount, table: table, entries: entries, files: files}, nil
}

// writeSnapshot 把逻辑快照帧写入块设备：块 0 为头部，其后每块 4096 字节
// 存放 payload 分块（末块零填充，满足块设备定长写要求）。
func writeSnapshot(dev block.Device, blob []byte) error {
	header := make([]byte, StoreBlockSize)
	copy(header[0:8], storeMagic[:])
	binary.LittleEndian.PutUint16(header[8:10], snapVersion)
	binary.LittleEndian.PutUint32(header[10:14], uint32(0)) // inodeCount 由调用方在 blob 内，这里保留 0
	binary.LittleEndian.PutUint32(header[14:18], uint32(len(blob)))
	binary.LittleEndian.PutUint32(header[18:22], crc32.ChecksumIEEE(blob))
	if err := dev.Write(0, header); err != nil {
		return err
	}
	for i := 0; i*StoreBlockSize < len(blob); i++ {
		start := i * StoreBlockSize
		end := start + StoreBlockSize
		chunk := make([]byte, StoreBlockSize)
		if end > len(blob) {
			end = len(blob)
		}
		copy(chunk, blob[start:end])
		if err := dev.Write(1+i, chunk); err != nil {
			return err
		}
	}
	return nil
}

// readSnapshot 从块设备读回并校验逻辑快照帧。
func readSnapshot(dev block.Device) (*snapshotBlob, error) {
	header, err := dev.Read(0)
	if err != nil {
		return nil, err
	}
	if len(header) != StoreBlockSize || string(header[:8]) != string(storeMagic[:]) {
		return nil, model.ErrCorrupt
	}
	ver := binary.LittleEndian.Uint16(header[8:10])
	if ver != snapVersion {
		return nil, model.ErrCorrupt
	}
	blobLen := int(binary.LittleEndian.Uint32(header[14:18]))
	wantCRC := binary.LittleEndian.Uint32(header[18:22])
	if blobLen <= 0 || blobLen > (1<<31) {
		return nil, model.ErrCorrupt
	}
	blocks := (blobLen + StoreBlockSize - 1) / StoreBlockSize
	blob := make([]byte, 0, blobLen)
	for i := 0; i < blocks; i++ {
		chunk, err := dev.Read(1 + i)
		if err != nil {
			return nil, err
		}
		blob = append(blob, chunk...)
	}
	blob = blob[:blobLen]
	if crc32.ChecksumIEEE(blob) != wantCRC {
		return nil, model.ErrCorrupt
	}
	return decodeSnapshot(blob)
}

// Save 把当前一致状态快照写入绑定的块设备。调用点应在静止点或借助
// FS 写锁获得一致视图。无设备时返回 model.ErrBadOption。
func (f *FS) Save() error {
	f.mu.Lock()
	dev := f.dev
	if dev == nil {
		f.mu.Unlock()
		return model.ErrBadOption
	}
	entries := make([]NameEntry, 0, f.dir.Count())
	for _, e := range f.dir.Snapshot() {
		if e.Path != "/" {
			entries = append(entries, NameEntry{Path: e.Path, Inode: e.Inode})
		}
	}
	blob := encodeSnapshot(f.tab.Total(), f.tab, entries, f.data)
	err := writeSnapshot(dev, blob)
	f.mu.Unlock()
	if err != nil {
		f.saveFail.Add(1)
		return err
	}
	f.saveOK.Add(1)
	return nil
}

// OpenFS 从块设备快照重新挂载一个 FS：inode 表、目录名、文件内容全部
// 从磁盘字节重建，内存状态与落盘内容一致。
func OpenFS(dev block.Device) (*FS, error) {
	snap, err := readSnapshot(dev)
	if err != nil {
		return nil, err
	}
	f := &FS{
		tab:  snap.table,
		dir:  dir.New(),
		data: snap.files,
		dev:  dev,
	}
	for _, e := range snap.entries {
		if err := f.dir.Link(e.Path, e.Inode); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// DiskAccount 是“只看磁盘内容”的独立对账结果：不依赖重放后的内存
// 计数，直接从快照中的目录项统计被引用的不同 inode 数。
type DiskAccount struct {
	InodeCount      int // 快照声明的 inode 池容量
	DirEntries      int // 磁盘上的文件目录项数
	DistinctInodes  int // 目录项引用的不同 inode 数
	TableUsed       int // 快照内 inode 表记录的在用数
	AvailableByDisk int // InodeCount - DistinctInodes
}

// RecountDisk 读取设备上的最新快照并给出磁盘口径的 inode 账目。
func RecountDisk(dev block.Device) (DiskAccount, error) {
	snap, err := readSnapshot(dev)
	if err != nil {
		return DiskAccount{}, err
	}
	seen := make(map[int]bool, len(snap.entries))
	for _, e := range snap.entries {
		seen[e.Inode] = true
	}
	return DiskAccount{
		InodeCount:      snap.inodeCount,
		DirEntries:      len(snap.entries),
		DistinctInodes:  len(seen),
		TableUsed:       snap.table.Used(),
		AvailableByDisk: snap.inodeCount - len(seen),
	}, nil
}
