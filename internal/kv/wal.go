package kv

import (
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"

	"gofs/internal/model"
)

// WAL 是带 CRC 帧校验的追加写日志。
//
// 帧格式：[4B 载荷长度 LE][4B CRC32-IEEE(载荷) LE][载荷]。
// 强杀可能在文件尾部留下半帧（torn frame），重放时在该帧处停止并报告
// Torn=true；调用方据此截断尾部即可。已成功 Append 的帧其头部与载荷
// 都已完成 write 系统调用，不会是半帧。
type WAL struct {
	f *os.File
	n int64 // 已写入字节数（含帧头）
}

// Create 新建或截断日志文件。
func CreateWAL(path string) (*WAL, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &WAL{f: f}, nil
}

// OpenWAL 以追加读写方式打开已有日志（不存在则创建），不截断。
func OpenWAL(path string) (*WAL, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &WAL{f: f, n: st.Size()}, nil
}

// Name 返回底层文件路径。
func (w *WAL) Name() string { return w.f.Name() }

// Size 返回日志当前字节数（以内存记账为准）。
func (w *WAL) Size() int64 { return w.n }

// Append 追加一帧完整载荷（帧头+载荷组装为连续缓冲，单次 write 系统调用）。
func (w *WAL) Append(payload []byte) error {
	if len(payload) == 0 {
		return model.ErrBadOption
	}
	frame := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint32(frame[:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(payload))
	copy(frame[8:], payload)
	if _, err := writeFull(w.f, frame); err != nil {
		return err
	}
	w.n += int64(len(frame))
	return nil
}

// Sync 把文件数据刷到持久介质。
func (w *WAL) Sync() error { return w.f.Sync() }

// Reset 截断日志并把偏移归零（检查点轮转后使用）。
func (w *WAL) Reset() error {
	if err := w.f.Truncate(0); err != nil {
		return err
	}
	if _, err := w.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	w.n = 0
	return nil
}

// Close 关闭文件。
func (w *WAL) Close() error { return w.f.Close() }

// ReplayPayloads 顺序重放完整且校验通过的帧。
// 返回处理的帧数、是否遇到尾部半帧、以及回调/校验错误。
// CRC 不匹配（非尾部截断）返回 model.ErrCorrupt。
func (w *WAL) ReplayPayloads(fn func(payload []byte) error) (count int, torn bool, err error) {
	raw, err := os.ReadFile(w.f.Name())
	if err != nil {
		return 0, false, err
	}
	off := 0
	for off+8 <= len(raw) {
		n := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		sum := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		bodyStart := off + 8
		if n <= 0 || bodyStart+n > len(raw) {
			// 长度越界：视为尾部半帧（强杀残留），停止重放。
			return count, true, nil
		}
		body := raw[bodyStart : bodyStart+n]
		if crc32.ChecksumIEEE(body) != sum {
			// 帧完整但校验失败：真实损坏，不能静默跳过。
			return count, false, model.ErrCorrupt
		}
		if err := fn(body); err != nil {
			return count, false, err
		}
		count++
		off = bodyStart + n
	}
	if off < len(raw) {
		torn = true // 不足一个帧头的残留
	}
	return count, torn, nil
}

// writeFull 循环写完全部字节（常规文件的 write 也可能短写）。
func writeFull(f *os.File, b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n, err := f.Write(b)
		total += n
		if err != nil {
			return total, err
		}
		if n <= 0 {
			return total, io.ErrShortWrite
		}
		b = b[n:]
	}
	return total, nil
}
