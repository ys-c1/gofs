package dual

import (
	"encoding/binary"
	"io"
	"log"
	"net"
	"sync"

	"gofs/internal/kv"
)

// NodeServer 是真实实例进程内的 RPC 服务端：每个连接一个读循环，
// 请求在连接内串行、跨连接并发（Store 自身线程安全）。
type NodeServer struct {
	id   string
	s    *kv.Store
	ln   net.Listener
	wg   sync.WaitGroup
	stop chan struct{}
	once sync.Once
}

// ListenNode 在 addr 上启动节点服务（addr 形如 127.0.0.1:0 时由系统分配）。
func ListenNode(id, addr string, s *kv.Store) (*NodeServer, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &NodeServer{id: id, s: s, ln: ln, stop: make(chan struct{})}
	srv.wg.Add(1)
	go srv.acceptLoop()
	return srv, nil
}

// Addr 返回实际监听地址。
func (s *NodeServer) Addr() string { return s.ln.Addr().String() }

// ID 返回节点标识。
func (s *NodeServer) ID() string { return s.id }

func (s *NodeServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
			}
			return
		}
		s.wg.Add(1)
		go s.serveConn(conn)
	}
}

func (s *NodeServer) serveConn(conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	for {
		payload, err := readFrame(conn)
		if err != nil {
			if err != io.EOF {
				log.Printf("node %s: read frame: %v", s.id, err)
			}
			return
		}
		resp := s.dispatch(payload)
		if err := writeFrame(conn, resp); err != nil {
			return
		}
	}
}

// dispatch 处理一帧请求，返回响应帧载荷。
func (s *NodeServer) dispatch(p []byte) []byte {
	if len(p) == 0 {
		return encodeStatusResponse(0, statusError, "empty frame")
	}
	msg := p[0]
	body := p[1:]
	switch msg {
	case msgPing:
		return encodeStatusResponse(msg, statusOK, "")
	case msgSync:
		if err := s.s.Sync(); err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		return encodeStatusResponse(msg, statusOK, "")
	case msgPut:
		rec, err := kv.DecodeRecord(body)
		if err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		outcome, err := s.s.Apply(rec)
		if err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		return encodePutResponse(outcome)
	case msgGet:
		key, err := decodeKeyRequest(body)
		if err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		v, ok := s.s.Get(key)
		return encodeGetResponse(v, ok)
	case msgScan:
		lo, hi, err := decodeRangeRequest(body)
		if err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		return encodeScanResponse(s.s.Scan(lo, hi))
	case msgDigest:
		lo, hi, err := decodeRangeRequest(body)
		if err != nil {
			return encodeStatusResponse(msg, statusError, err.Error())
		}
		c, sum, max := s.s.Digest(lo, hi)
		return encodeDigestResponse(Digest{Count: c, Checksum: sum, MaxSeq: max})
	default:
		return encodeStatusResponse(msg, statusError, "unknown message")
	}
}

// Close 停止监听并等待连接循环退出（不关闭底层 Store，由进程主流程负责）。
func (s *NodeServer) Close() error {
	s.once.Do(func() { close(s.stop) })
	return s.ln.Close()
}

// Wait 等待所有连接处理结束。
func (s *NodeServer) Wait() { s.wg.Wait() }

func decodeKeyRequest(body []byte) (string, error) {
	if len(body) < 4 {
		return "", errBadFrame
	}
	n := int(binary.BigEndian.Uint32(body[:4]))
	if 4+n > len(body) {
		return "", errBadFrame
	}
	return string(body[4 : 4+n]), nil
}

func decodeRangeRequest(body []byte) (lo, hi string, err error) {
	off := 0
	readStr := func() (string, error) {
		if off+4 > len(body) {
			return "", errBadFrame
		}
		n := int(binary.BigEndian.Uint32(body[off : off+4]))
		off += 4
		if off+n > len(body) {
			return "", errBadFrame
		}
		s := string(body[off : off+n])
		off += n
		return s, nil
	}
	if lo, err = readStr(); err != nil {
		return "", "", err
	}
	if hi, err = readStr(); err != nil {
		return "", "", err
	}
	return lo, hi, nil
}
