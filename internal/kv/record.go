// Package kv 是双写迁移使用的版本化键值存储底座。
//
// 每条写入都是一条带全局提交序号 Seq 的 Record：
//   - Seq 由切换代理（dual.Outbox）在提交点单调分配，同一主键的新旧完全由 Seq 决定；
//   - Store 按 Seq 做版本化覆盖（高序号胜出），因此乱序到达、重复投递、
//     失败重试都不会让旧值遮蔽新值；
//   - Record 先写带 CRC 的 WAL 再进入内存表，进程被强杀后可重放恢复；
//   - 定期 Checkpoint 生成快照并轮转 WAL，保证长期运行日志有界、重放耗时平稳。
package kv

import (
	"encoding/binary"
	"errors"
)

// ErrClosed 表示 Store/WAL 已关闭。
var ErrClosed = errors.New("kv: store closed")

// Record 是一条版本化写记录（删除用 Tombstone=true 且 Value 为空）。
type Record struct {
	Seq       uint64 // 全局提交序号，同一记录的所有副本与重试共用
	OpID      string // 客户端幂等键；为空时以 Seq 去重
	Key       string
	Value     []byte
	Tombstone bool
}

// Version 是 Store 内某个键当前可见的版本。
type Version struct {
	Key       string
	Seq       uint64
	OpID      string
	Value     []byte
	Tombstone bool
}

// ApplyOutcome 是一次 Apply 的结果。
type ApplyOutcome int

const (
	// Applied 表示记录成为该键的新版本并已落 WAL。
	Applied ApplyOutcome = iota
	// Stale 表示记录序号不高于当前版本，被版本规则丢弃（重复/乱序/迟到旧写）。
	Stale
)

// codecVersion 是 Record 二进制编码版本。
const codecVersion byte = 1

// EncodeRecord 把 Record 编码为自描述二进制：
//
//	[1B version][1B flags][8B Seq LE]
//	[4B OpID 长度][OpID]
//	[4B Key 长度][Key]
//	[4B Value 长度][Value]
func EncodeRecord(r Record) []byte {
	op := []byte(r.OpID)
	key := []byte(r.Key)
	val := r.Value
	if val == nil {
		val = []byte{}
	}
	buf := make([]byte, 0, 2+8+4+len(op)+4+len(key)+4+len(val))
	buf = append(buf, codecVersion)
	var flags byte
	if r.Tombstone {
		flags |= 1
	}
	buf = append(buf, flags)
	var u8 [8]byte
	binary.LittleEndian.PutUint64(u8[:], r.Seq)
	buf = append(buf, u8[:]...)
	var u4 [4]byte
	binary.LittleEndian.PutUint32(u4[:], uint32(len(op)))
	buf = append(buf, u4[:]...)
	buf = append(buf, op...)
	binary.LittleEndian.PutUint32(u4[:], uint32(len(key)))
	buf = append(buf, u4[:]...)
	buf = append(buf, key...)
	binary.LittleEndian.PutUint32(u4[:], uint32(len(val)))
	buf = append(buf, u4[:]...)
	buf = append(buf, val...)
	return buf
}

// DecodeRecord 是 EncodeRecord 的逆操作，任何越界/版本不符都返回错误。
func DecodeRecord(b []byte) (Record, error) {
	var r Record
	if len(b) < 2+8 {
		return r, errors.New("kv: record too short")
	}
	if b[0] != codecVersion {
		return r, errors.New("kv: unsupported record version")
	}
	r.Tombstone = b[1]&1 != 0
	off := 2
	r.Seq = binary.LittleEndian.Uint64(b[off : off+8])
	off += 8
	readBytes := func() ([]byte, error) {
		if off+4 > len(b) {
			return nil, errors.New("kv: truncated length")
		}
		n := int(binary.LittleEndian.Uint32(b[off : off+4]))
		off += 4
		if n < 0 || off+n > len(b) {
			return nil, errors.New("kv: truncated payload")
		}
		out := append([]byte(nil), b[off:off+n]...)
		off += n
		return out, nil
	}
	op, err := readBytes()
	if err != nil {
		return r, err
	}
	r.OpID = string(op)
	key, err := readBytes()
	if err != nil {
		return r, err
	}
	r.Key = string(key)
	val, err := readBytes()
	if err != nil {
		return r, err
	}
	r.Value = val
	return r, nil
}
