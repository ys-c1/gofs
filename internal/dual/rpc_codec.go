package dual

import (
	"encoding/binary"
	"errors"

	"gofs/internal/kv"
)

// ---- 请求编码（payload 首字节为消息类型）----

func encodePutRequest(rec kv.Record) []byte {
	rb := kv.EncodeRecord(rec)
	p := make([]byte, 0, 1+len(rb))
	p = append(p, msgPut)
	p = append(p, rb...)
	return p
}

func encodeGetRequest(key string) []byte {
	k := []byte(key)
	p := make([]byte, 5+len(k))
	p[0] = msgGet
	binary.BigEndian.PutUint32(p[1:5], uint32(len(k)))
	copy(p[5:], k)
	return p
}

func encodeRangeRequest(msg byte, lo, hi string) []byte {
	lb, hb := []byte(lo), []byte(hi)
	p := make([]byte, 1+4+len(lb)+4+len(hb))
	p[0] = msg
	off := 1
	binary.BigEndian.PutUint32(p[off:off+4], uint32(len(lb)))
	off += 4
	copy(p[off:], lb)
	off += len(lb)
	binary.BigEndian.PutUint32(p[off:off+4], uint32(len(hb)))
	off += 4
	copy(p[off:], hb)
	return p
}

func encodeSimpleRequest(msg byte) []byte { return []byte{msg} }

// ---- 响应编码 ----

func encodeStatusResponse(reqType, status byte, msg string) []byte {
	p := []byte{reqType | respFlag, status}
	if status == statusError {
		p = append(p, []byte(msg)...)
	}
	return p
}

func encodePutResponse(outcome kv.ApplyOutcome) []byte {
	return []byte{msgPut | respFlag, statusOK, byte(outcome)}
}

func encodeGetResponse(v kv.Version, found bool) []byte {
	if !found {
		return []byte{msgGet | respFlag, statusNotFound}
	}
	rec := kv.Record{Seq: v.Seq, OpID: v.OpID, Key: v.Key, Value: v.Value, Tombstone: v.Tombstone}
	rb := kv.EncodeRecord(rec)
	p := make([]byte, 0, 2+len(rb))
	p = append(p, msgGet|respFlag, statusOK)
	p = append(p, rb...)
	return p
}

func encodeScanResponse(vs []kv.Version) []byte {
	p := make([]byte, 2+4)
	p[0] = msgScan | respFlag
	p[1] = statusOK
	binary.BigEndian.PutUint32(p[2:6], uint32(len(vs)))
	for _, v := range vs {
		rec := kv.Record{Seq: v.Seq, OpID: v.OpID, Key: v.Key, Value: v.Value, Tombstone: v.Tombstone}
		rb := kv.EncodeRecord(rec)
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(rb)))
		p = append(p, l[:]...)
		p = append(p, rb...)
	}
	return p
}

func encodeDigestResponse(d Digest) []byte {
	p := make([]byte, 2+8*3)
	p[0] = msgDigest | respFlag
	p[1] = statusOK
	off := 2
	binary.BigEndian.PutUint64(p[off:off+8], uint64(d.Count))
	off += 8
	binary.BigEndian.PutUint64(p[off:off+8], d.Checksum)
	off += 8
	binary.BigEndian.PutUint64(p[off:off+8], d.MaxSeq)
	return p
}

// ---- 响应解码 ----

// decodeStatus 检查状态字节，返回 ok/notfound/error。
func decodeStatus(p []byte) (status byte, err error) {
	if len(p) < 2 {
		return statusError, errBadFrame
	}
	if p[0]&respFlag == 0 {
		return statusError, errBadFrame
	}
	st := p[1]
	if st == statusError {
		return st, errors.New(string(p[2:]))
	}
	return st, nil
}

func decodePutOutcome(p []byte) (kv.ApplyOutcome, error) {
	st, err := decodeStatus(p)
	if err != nil {
		return 0, err
	}
	if st != statusOK || len(p) < 3 {
		return 0, errBadFrame
	}
	return kv.ApplyOutcome(p[2]), nil
}

// decodeVersionRecord 从状态字节之后解码 Record（Key 可能为空，由调用方补）。
func decodeVersionRecord(p []byte) (kv.Version, error) {
	st, err := decodeStatus(p)
	if err != nil {
		return kv.Version{}, err
	}
	if st == statusNotFound {
		return kv.Version{}, nil
	}
	if st != statusOK || len(p) < 2 {
		return kv.Version{}, errBadFrame
	}
	rec, err := kv.DecodeRecord(p[2:])
	if err != nil {
		return kv.Version{}, err
	}
	return kv.Version{Key: rec.Key, Seq: rec.Seq, OpID: rec.OpID, Value: rec.Value, Tombstone: rec.Tombstone}, nil
}

func decodeScan(p []byte) ([]kv.Version, error) {
	st, err := decodeStatus(p)
	if err != nil {
		return nil, err
	}
	if st != statusOK || len(p) < 6 {
		return nil, errBadFrame
	}
	n := int(binary.BigEndian.Uint32(p[2:6]))
	off := 6
	out := make([]kv.Version, 0, n)
	for i := 0; i < n; i++ {
		if off+4 > len(p) {
			return nil, errBadFrame
		}
		ln := int(binary.BigEndian.Uint32(p[off : off+4]))
		off += 4
		if ln <= 0 || off+ln > len(p) {
			return nil, errBadFrame
		}
		rec, derr := kv.DecodeRecord(p[off : off+ln])
		if derr != nil {
			return nil, derr
		}
		off += ln
		out = append(out, kv.Version{Key: rec.Key, Seq: rec.Seq, OpID: rec.OpID, Value: rec.Value, Tombstone: rec.Tombstone})
	}
	return out, nil
}

func decodeDigest(p []byte) (Digest, error) {
	st, err := decodeStatus(p)
	if err != nil {
		return Digest{}, err
	}
	if st != statusOK || len(p) < 26 {
		return Digest{}, errBadFrame
	}
	return Digest{
		Count:    int(binary.BigEndian.Uint64(p[2:10])),
		Checksum: binary.BigEndian.Uint64(p[10:18]),
		MaxSeq:   binary.BigEndian.Uint64(p[18:26]),
	}, nil
}
