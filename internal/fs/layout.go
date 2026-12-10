// Package fs 在带校验的镜像块设备之上实现一个完整的小型文件系统：
// 超级块、块位图、inode 表、目录项、数据块（直接/间接寻址）、
// redo 日志，以及与 fsck 包配合的全量一致性扫描与修复。
package fs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"gofs/internal/block"
	"gofs/internal/model"
)

const (
	// BlockSize 是固定块大小。
	BlockSize = 4096
	// InodeSize 是磁盘 inode 记录的定长。
	InodeSize = 256
	// InodesPerBlock 是每块可容纳的 inode 数。
	InodesPerBlock = BlockSize / InodeSize
	// MaxDirect 是直接块指针数。
	MaxDirect = 12
	// PtrsPerBlock 是一个间接块可容纳的块号数。
	PtrsPerBlock = BlockSize / 4
	// NameLen 是目录项文件名最大长度。
	NameLen = 55
	// DirEntrySize 是定长目录项大小。
	DirEntrySize = 64
	// DirEntriesPerBlock 是每块目录项数。
	DirEntriesPerBlock = BlockSize / DirEntrySize

	flagFree = 0
	flagFile = 1
	flagDir  = 2

	magicV1 = 0x474F4653 // "GOFS"
)

// 超级块内固定布局的块号。
const (
	bnoSuper   = 0
	bnoBlockBM = 1
	bnoInodeBM = 2
	bnoInodeT  = 3
)

// onInode 是磁盘 inode 的定长编码（256 字节）。
type onInode struct {
	Flags    uint32 // 0=空闲 1=文件 2=目录
	LinkCnt  uint32
	Size     uint64
	Direct   [MaxDirect]uint32
	Indirect uint32
	Sum      [32]byte // 文件内容校验和（SHA-256），目录为零
	_        [4]byte
}

// DirEntry 是 64 字节定长目录项：inode(4) + name(55) + 保留(1) + crc(4)。
type DirEntry struct {
	Inode uint32
	Name  string
}

func encodeInode(ino *onInode) []byte {
	buf := make([]byte, InodeSize)
	binary.LittleEndian.PutUint32(buf[0:4], ino.Flags)
	binary.LittleEndian.PutUint32(buf[4:8], ino.LinkCnt)
	binary.LittleEndian.PutUint64(buf[8:16], ino.Size)
	for i := 0; i < MaxDirect; i++ {
		binary.LittleEndian.PutUint32(buf[16+4*i:20+4*i], ino.Direct[i])
	}
	binary.LittleEndian.PutUint32(buf[64:68], ino.Indirect)
	copy(buf[68:100], ino.Sum[:])
	return buf
}

func decodeInode(buf []byte) onInode {
	var ino onInode
	ino.Flags = binary.LittleEndian.Uint32(buf[0:4])
	ino.LinkCnt = binary.LittleEndian.Uint32(buf[4:8])
	ino.Size = binary.LittleEndian.Uint64(buf[8:16])
	for i := 0; i < MaxDirect; i++ {
		ino.Direct[i] = binary.LittleEndian.Uint32(buf[16+4*i : 20+4*i])
	}
	ino.Indirect = binary.LittleEndian.Uint32(buf[64:68])
	copy(ino.Sum[:], buf[68:100])
	return ino
}

func encodeDirEntry(e DirEntry) []byte {
	buf := make([]byte, DirEntrySize)
	binary.LittleEndian.PutUint32(buf[0:4], e.Inode)
	name := []byte(e.Name)
	if len(name) > NameLen {
		name = name[:NameLen]
	}
	copy(buf[4:4+NameLen], name)
	crc := crc32.ChecksumIEEE(buf[:DirEntrySize-4])
	binary.LittleEndian.PutUint32(buf[DirEntrySize-4:], crc)
	return buf
}

func decodeDirEntry(buf []byte) (DirEntry, error) {
	want := binary.LittleEndian.Uint32(buf[DirEntrySize-4:])
	if crc32.ChecksumIEEE(buf[:DirEntrySize-4]) != want {
		return DirEntry{}, model.ErrCorrupt
	}
	var e DirEntry
	e.Inode = binary.LittleEndian.Uint32(buf[0:4])
	tail := buf[4 : 4+NameLen]
	n := 0
	for n < len(tail) && tail[n] != 0 {
		n++
	}
	e.Name = string(tail[:n])
	return e, nil
}

// bitmap 工具：以字节位图表示若干编号是否占用。
func bmGet(bm []byte, id int) bool {
	return bm[id/8]&(1<<uint(id%8)) != 0
}

func bmSet(bm []byte, id int, on bool) {
	if on {
		bm[id/8] |= 1 << uint(id%8)
	} else {
		bm[id/8] &^= 1 << uint(id%8)
	}
}

// format 在设备上写入初始布局：超级块、两个位图、inode 表与根目录。
func format(dev *block.Mirror, inodeCount int) (*layout, error) {
	if inodeCount < 4 {
		return nil, fmt.Errorf("%w: inode 数至少为 4", model.ErrBadOption)
	}
	inodeBlocks := (inodeCount + InodesPerBlock - 1) / InodesPerBlock
	firstData := bnoInodeT + inodeBlocks
	logicalN := dev.LogicalBlocks()
	if firstData >= logicalN {
		return nil, fmt.Errorf("%w: 设备容量不足以容纳 %d 个 inode（需要 %d 块）", model.ErrNoSpace, inodeCount, firstData)
	}
	L := &layout{
		BlockSize: BlockSize, InodeCount: inodeCount,
		InodeBlocks: inodeBlocks, FirstData: firstData,
		BlockBMLen: (logicalN + 7) / 8, InodeBMLen: (inodeCount + 7) / 8,
	}
	zero := make([]byte, BlockSize)
	// 元数据块全部先清零落盘（两份副本同步）。
	for b := 0; b < firstData; b++ {
		if err := dev.Write(b, zero); err != nil {
			return nil, err
		}
	}
	// 超级块。
	sb := make([]byte, BlockSize)
	binary.LittleEndian.PutUint32(sb[0:4], magicV1)
	binary.LittleEndian.PutUint32(sb[4:8], uint32(inodeCount))
	binary.LittleEndian.PutUint32(sb[8:12], uint32(firstData))
	binary.LittleEndian.PutUint32(sb[12:16], uint32(logicalN))
	if err := dev.Write(bnoSuper, sb); err != nil {
		return nil, err
	}
	// 块位图：元数据区域标记为占用，数据区空闲。
	bbm := make([]byte, L.BlockBMLen)
	for b := 0; b < firstData; b++ {
		bmSet(bbm, b, true)
	}
	if err := writeBitmap(dev, bnoBlockBM, bbm); err != nil {
		return nil, err
	}
	// inode 位图：inode 1（根目录）占用，0 保留为空闲哨兵。
	ibm := make([]byte, L.InodeBMLen)
	bmSet(ibm, 1, true)
	if err := writeBitmap(dev, bnoInodeBM, ibm); err != nil {
		return nil, err
	}
	// 根目录 inode（id=1），目录内容块随后分配。
	rootData := allocBlockNow(dev, bbm, firstData, logicalN)
	if rootData < 0 {
		return nil, fmt.Errorf("%w: 无法分配根目录块", model.ErrNoSpace)
	}
	root := &onInode{Flags: flagDir, LinkCnt: 1, Size: 0, Indirect: 0}
	root.Direct[0] = uint32(rootData)
	if err := writeInode(dev, 1, root); err != nil {
		return nil, err
	}
	if err := dev.Write(rootData, make([]byte, BlockSize)); err != nil {
		return nil, err
	}
	return L, nil
}

type layout struct {
	BlockSize   int
	InodeCount  int
	InodeBlocks int
	FirstData   int
	BlockBMLen  int
	InodeBMLen  int
}

func readLayout(dev *block.Mirror) (*layout, error) {
	sb, err := dev.Read(bnoSuper)
	if err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint32(sb[0:4]) != magicV1 {
		return nil, errors.Join(model.ErrCorrupt, errors.New("超级块魔数错误"))
	}
	inodeCount := int(binary.LittleEndian.Uint32(sb[4:8]))
	firstData := int(binary.LittleEndian.Uint32(sb[8:12]))
	if inodeCount < 4 || firstData != bnoInodeT+(inodeCount+InodesPerBlock-1)/InodesPerBlock {
		return nil, model.ErrCorrupt
	}
	inodeBlocks := (inodeCount + InodesPerBlock - 1) / InodesPerBlock
	return &layout{
		BlockSize: BlockSize, InodeCount: inodeCount,
		InodeBlocks: inodeBlocks, FirstData: firstData,
		BlockBMLen: (dev.LogicalBlocks() + 7) / 8,
		InodeBMLen: (inodeCount + 7) / 8,
	}, nil
}

func writeBitmap(dev blockDevice, bno int, bm []byte) error {
	buf := make([]byte, BlockSize)
	copy(buf, bm)
	return dev.Write(bno, buf)
}

func readBitmap(dev blockDevice, bno, length int) ([]byte, error) {
	buf, err := dev.Read(bno)
	if err != nil {
		return nil, err
	}
	out := make([]byte, length)
	copy(out, buf[:length])
	return out, nil
}

func inodeBlock(id int) int { return bnoInodeT + id/InodesPerBlock }

func writeInode(dev blockDevice, id int, ino *onInode) error {
	bno := inodeBlock(id)
	buf, err := dev.Read(bno)
	if err != nil {
		return err
	}
	off := (id % InodesPerBlock) * InodeSize
	copy(buf[off:off+InodeSize], encodeInode(ino))
	return dev.Write(bno, buf)
}

func readInode(dev blockDevice, id int) (onInode, error) {
	buf, err := dev.Read(inodeBlock(id))
	if err != nil {
		return onInode{}, err
	}
	off := (id % InodesPerBlock) * InodeSize
	return decodeInode(buf[off : off+InodeSize]), nil
}

// allocBlockNow 在位图中找一个空闲数据块，标记占用并落盘，返回块号。
func allocBlockNow(dev blockDevice, bbm []byte, firstData, logicalN int) int {
	for b := firstData; b < logicalN; b++ {
		if !bmGet(bbm, b) {
			bmSet(bbm, b, true)
			_ = writeBitmap(dev, bnoBlockBM, bbm)
			return b
		}
	}
	return -1
}
