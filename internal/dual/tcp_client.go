package dual

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/kv"
)

// rpcTimeout 是单次 RPC 的默认超时；代理层的重试会覆盖实例重启窗口。
const rpcTimeout = 5 * time.Second

// Conn 是一条串行化的 RPC 连接（同一时刻只允许一个在途请求）。
type Conn struct {
	conn net.Conn
}

func dialConn(ctx context.Context, addr string) (*Conn, error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true) // 小帧 RPC 禁用 Nagle，避免与延迟 ACK 叠加产生毫秒级停顿
	}
	return &Conn{conn: c}, nil
} // Call 发送一帧并读取响应帧，返回响应载荷。
func (c *Conn) Call(ctx context.Context, req []byte) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(rpcTimeout)
	}
	_ = c.conn.SetDeadline(deadline)
	if err := writeFrame(c.conn, req); err != nil {
		return nil, err
	}
	resp, err := readFrame(c.conn)
	if err != nil {
		return nil, err
	}
	_ = c.conn.SetDeadline(time.Time{})
	return resp, nil
}

func (c *Conn) Close() error { return c.conn.Close() }

// Pool 是到一个节点的连接池：空闲连接复用，峰值并发可临时新建，
// 归还时空闲槽满则关闭多余连接。出错的连接直接丢弃。
type Pool struct {
	size int
	once sync.Once
	addr atomic.Pointer[string]
	mu   sync.Mutex
	idle chan *Conn
}

// NewPool 创建连接池（size 为保留的空闲连接数）。
func NewPool(addr string, size int) *Pool {
	if size <= 0 {
		size = 8
	}
	p := &Pool{size: size, idle: make(chan *Conn, size)}
	p.addr.Store(&addr)
	return p
}

// Addr 返回当前目标地址（重启换端口后可通过 SetAddr 更新）。
func (p *Pool) Addr() string {
	if a := p.addr.Load(); a != nil {
		return *a
	}
	return ""
}

// SetAddr 更新目标地址。
func (p *Pool) SetAddr(addr string) { p.addr.Store(&addr) }

// ResetIdle 关闭并清空所有空闲连接（节点强杀重启、更换端口后调用）。
func (p *Pool) ResetIdle() {
	for {
		select {
		case c := <-p.idle:
			if c != nil {
				_ = c.Close()
			}
		default:
			return
		}
	}
}

func (p *Pool) acquire(ctx context.Context) (*Conn, error) {
	select {
	case c := <-p.idle:
		if c != nil {
			return c, nil
		}
	default:
	}
	return dialConn(ctx, p.Addr())
}

func (p *Pool) release(c *Conn) {
	if c == nil {
		return
	}
	select {
	case p.idle <- c:
	default:
		_ = c.Close()
	}
}

// Do 在一条连接上执行 fn；fn 返回错误时连接被丢弃。
func (p *Pool) Do(ctx context.Context, fn func(*Conn) error) error {
	c, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	if err := fn(c); err != nil {
		_ = c.Close()
		return err
	}
	p.release(c)
	return nil
}

// Close 关闭所有空闲连接（幂等）。
func (p *Pool) Close() {
	p.once.Do(func() {
		p.mu.Lock()
		close(p.idle)
		p.mu.Unlock()
		for c := range p.idle {
			_ = c.Close()
		}
	})
}

// TCPClient 是通过 TCP 访问真实节点进程的 Replica。
type TCPClient struct {
	id   string
	pool *Pool
}

// NewTCPClient 连接 addr 上的节点。
func NewTCPClient(id, addr string, poolSize int) *TCPClient {
	return &TCPClient{id: id, pool: NewPool(addr, poolSize)}
}

// ID 实现 Replica。
func (c *TCPClient) ID() string { return c.id }

// Addr 返回节点地址。
func (c *TCPClient) Addr() string { return c.pool.Addr() }

// SetAddr 更新节点地址并清空旧连接（实例重启换端口时使用）。
func (c *TCPClient) SetAddr(addr string) {
	c.pool.SetAddr(addr)
	c.pool.ResetIdle()
}

// Put 实现 Replica。
func (c *TCPClient) Put(ctx context.Context, rec kv.Record) (kv.ApplyOutcome, error) {
	var outcome kv.ApplyOutcome
	err := c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodePutRequest(rec))
		if err != nil {
			return err
		}
		out, err := decodePutOutcome(resp)
		if err != nil {
			return err
		}
		outcome = out
		return nil
	})
	return outcome, err
}

// Get 实现 Replica；键不存在返回 (零值,false,nil)。
func (c *TCPClient) Get(ctx context.Context, key string) (kv.Version, bool, error) {
	var v kv.Version
	found := false
	err := c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodeGetRequest(key))
		if err != nil {
			return err
		}
		st, err := decodeStatus(resp)
		if err != nil {
			return err
		}
		if st == statusNotFound {
			return nil
		}
		v, err = decodeVersionRecord(resp)
		if err != nil {
			return err
		}
		v.Key = key
		found = true
		return nil
	})
	return v, found, err
}

// Scan 实现 Replica。
func (c *TCPClient) Scan(ctx context.Context, lo, hi string) ([]kv.Version, error) {
	var vs []kv.Version
	err := c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodeRangeRequest(msgScan, lo, hi))
		if err != nil {
			return err
		}
		vs, err = decodeScan(resp)
		return err
	})
	return vs, err
}

// Digest 实现 Replica。
func (c *TCPClient) Digest(ctx context.Context, lo, hi string) (Digest, error) {
	var d Digest
	err := c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodeRangeRequest(msgDigest, lo, hi))
		if err != nil {
			return err
		}
		d, err = decodeDigest(resp)
		return err
	})
	return d, err
}

// Sync 实现 Replica。
func (c *TCPClient) Sync(ctx context.Context) error {
	return c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodeSimpleRequest(msgSync))
		if err != nil {
			return err
		}
		_, err = decodeStatus(resp)
		return err
	})
}

// Ping 探测节点存活。
func (c *TCPClient) Ping(ctx context.Context) error {
	return c.pool.Do(ctx, func(conn *Conn) error {
		resp, err := conn.Call(ctx, encodeSimpleRequest(msgPing))
		if err != nil {
			return err
		}
		_, err = decodeStatus(resp)
		return err
	})
}

// Close 实现 Replica。
func (c *TCPClient) Close() error {
	c.pool.Close()
	return nil
}

// WaitReady 轮询直到节点可 Ping 或超时。
func WaitReady(ctx context.Context, c *TCPClient, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	interval := 10 * time.Millisecond
	for {
		if err := c.Ping(ctx); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s not ready within %s", c.id, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
