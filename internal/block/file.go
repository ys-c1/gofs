package block

import (
	"os"

	"gofs/internal/model"
)

// File 是文件支撑的块设备：逻辑块固定 size 字节，块 bno 对应文件内
// 偏移 bno*size。用于把元数据快照落到真实磁盘文件并在“重启”后重新
// 挂载（同一进程内重新打开句柄即可模拟一次干净重启）。
//
// 与 Mem 不同，File 不做逐块 CRC——上层快照帧自带 CRC32 校验；文件
// 本身由操作系统保证写入持久性（需要落盘时调用 Sync）。
type File struct {
	f      *os.File
	blocks int
	size   int
}

// NewFile 创建（或打开并截断到）blocks*size 字节的块设备文件。
func NewFile(path string, blocks, size int) (*File, error) {
	if blocks <= 0 || size <= 0 {
		return nil, model.ErrBadOption
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(int64(blocks) * int64(size)); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &File{f: f, blocks: blocks, size: size}, nil
}

// OpenFile 打开已存在的块设备文件，不截断。
func OpenFile(path string, blocks, size int) (*File, error) {
	if blocks <= 0 || size <= 0 {
		return nil, model.ErrBadOption
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	return &File{f: f, blocks: blocks, size: size}, nil
}

// Read 读一块并返回副本。
func (d *File) Read(bno int) ([]byte, error) {
	if bno < 0 || bno >= d.blocks {
		return nil, model.ErrBadOption
	}
	buf := make([]byte, d.size)
	n, err := d.f.ReadAt(buf, int64(bno)*int64(d.size))
	if err != nil && n == 0 {
		return nil, err
	}
	if n != d.size {
		return nil, model.ErrCorrupt
	}
	return buf, nil
}

// Write 写一整块；data 长度必须等于块大小。
func (d *File) Write(bno int, data []byte) error {
	if bno < 0 || bno >= d.blocks {
		return model.ErrBadOption
	}
	if len(data) != d.size {
		return model.ErrBadOption
	}
	n, err := d.f.WriteAt(data, int64(bno)*int64(d.size))
	if err != nil {
		return err
	}
	if n != d.size {
		return model.ErrCorrupt
	}
	return nil
}

// Sync 把数据刷到磁盘。
func (d *File) Sync() error { return d.f.Sync() }

// Close 关闭底层文件。
func (d *File) Close() error { return d.f.Close() }

// Blocks 返回块数；BlockSize 返回每块字节数。
func (d *File) Blocks() int    { return d.blocks }
func (d *File) BlockSize() int { return d.size }
