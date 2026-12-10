package dual

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// 极简二进制 RPC 帧协议（loopback）：
//
//	帧 = [4B 大端长度][payload]
//	payload 首字节为消息类型；响应类型 = 请求类型 | respFlag，
//	响应 payload 第 0 字节为状态：0=ok，1=notfound，2=error（后接 UTF-8 信息）。
const (
	respFlag byte = 0x80

	msgPut    byte = 1
	msgGet    byte = 2
	msgScan   byte = 3
	msgDigest byte = 4
	msgSync   byte = 5
	msgPing   byte = 6

	statusOK        byte = 0
	statusNotFound  byte = 1
	statusError     byte = 2
	maxFramePayload      = 64 << 20 // 64MiB，足够全量 Scan
)

var errBadFrame = errors.New("dual: bad rpc frame")

// writeFrame 写一帧（帧头与载荷组装为连续缓冲，循环写满，避免短写与多余系统调用）。
func writeFrame(w io.Writer, payload []byte) error {
	if len(payload) > maxFramePayload {
		return fmt.Errorf("dual: frame too large: %d", len(payload))
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)
	return writeFull(w, frame)
}

// writeFull 循环写完全部字节。
func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// readFrame 读一帧（返回 payload 的新切片）。
func readFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxFramePayload {
		return nil, errBadFrame
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// frameType 取帧类型字节。
func frameType(p []byte) byte {
	if len(p) == 0 {
		return 0
	}
	return p[0]
}

// errFromStatus 解析错误状态。
func errFromStatus(p []byte) error {
	if len(p) >= 1 && p[0] == statusError {
		return fmt.Errorf("dual: node error: %s", string(p[1:]))
	}
	return nil
}
