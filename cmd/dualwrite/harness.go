package main

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/dual"
	"gofs/internal/kv"
)

func newRand(seed int64) *rand.Rand { return rand.New(rand.NewSource(seed)) }

// nodeProc 管理一个作为独立 OS 进程运行的节点。
type nodeProc struct {
	id      string
	dir     string
	addr    string
	exe     string
	logPath string

	cmd    *exec.Cmd
	logf   *os.File
	client *dual.TCPClient

	killed   atomic.Bool
	stopOnce sync.Once
}

// freeAddr 挑选一个当前空闲的 loopback 端口。
func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr, nil
}

// startNodeProcess 以当前可执行文件的 `node` 子命令启动一个真实节点进程。
// poolSize 是驱动侧到该节点的连接池保留连接数（建议与压测 worker 数相当）。
func startNodeProcess(exe, id, root, logDir string, poolSize int) (*nodeProc, error) {
	addr, err := freeAddr()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "node-"+id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	logPath := filepath.Join(logDir, id+".log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	np := &nodeProc{id: id, dir: dir, addr: addr, exe: exe, logPath: logPath, logf: logf}
	if err := np.spawn(); err != nil {
		_ = logf.Close()
		return nil, err
	}
	np.client = dual.NewTCPClient(id, addr, poolSize)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := dual.WaitReady(ctx, np.client, 20*time.Second); err != nil {
		tail := readLogTail(logPath)
		return np, fmt.Errorf("node %s not ready: %v\nlog tail:\n%s", id, err, tail)
	}
	return np, nil
}

// spawn 启动（或重启）节点进程。
func (np *nodeProc) spawn() error {
	cmd := exec.Command(np.exe, "node", "--id", np.id, "--dir", np.dir, "--addr", np.addr)
	cmd.Stdout = np.logf
	cmd.Stderr = np.logf
	if err := cmd.Start(); err != nil {
		return err
	}
	np.cmd = cmd
	np.killed.Store(false)
	return nil
}

// kill9 发送 SIGKILL 并回收子进程（模拟实例被强杀）。
func (np *nodeProc) kill9() error {
	if np.cmd == nil || np.cmd.Process == nil {
		return nil
	}
	np.killed.Store(true)
	_ = np.cmd.Process.Kill()
	_ = np.cmd.Wait()
	return nil
}

// restart 以同一数据目录重新启动节点并等待就绪。
// 每次重启都申请【新端口】并切换客户端地址、清空旧连接池，避免强杀后
// 旧监听端口在 WSL/沙箱下短暂占用导致 bind 竞争；启动/就绪失败则重试。
func (np *nodeProc) restart() error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		addr, err := freeAddr()
		if err != nil {
			return err
		}
		np.addr = addr
		np.client.SetAddr(addr)
		if err := np.spawn(); err != nil {
			lastErr = err
			time.Sleep(200 * time.Millisecond)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err = dual.WaitReady(ctx, np.client, 15*time.Second)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		// 启动后未就绪（常见于端口绑定失败进程已退出）：回收残留后重试。
		_ = np.kill9()
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("restart node %s after 3 attempts: %w", np.id, lastErr)
}

// stop 优雅结束（验收清理用；演练中的强杀走 kill9）。幂等。
func (np *nodeProc) stop() {
	np.stopOnce.Do(func() {
		if np.client != nil {
			_ = np.client.Close()
		}
		if np.cmd != nil && np.cmd.Process != nil {
			_ = np.cmd.Process.Signal(os.Interrupt)
			done := make(chan struct{})
			go func() { _ = np.cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = np.cmd.Process.Kill()
				<-done
			}
		}
		if np.logf != nil {
			_ = np.logf.Close()
		}
	})
}

func readLogTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "(no log)"
	}
	if len(b) > 2000 {
		b = b[len(b)-2000:]
	}
	return string(b)
}

// seededRecord 构造种子数据记录（占用 Seq 1..seedKeys 段）。
func seededRecord(i int) kv.Record {
	key := fmt.Sprintf("seed-%06d", i)
	return kv.Record{
		Seq:   uint64(i + 1),
		OpID:  fmt.Sprintf("seed-op-%06d", i),
		Key:   key,
		Value: []byte(fmt.Sprintf("seed-value-%06d", i)),
	}
}

// measureDirectPuts 并发向单个节点直接写入 n 条记录，返回 ops/s 与写延迟直方图。
func measureDirectPuts(ctx context.Context, c *dual.TCPClient, n, workers int, prefix string, valueSize int) (float64, *dual.Histogram, error) {
	if workers <= 0 {
		workers = 16
	}
	val := make([]byte, valueSize)
	for i := range val {
		val[i] = byte('a' + (i % 26))
	}
	h := dual.NewHistogram()
	var counter atomic.Uint64
	jobs := make(chan struct{}, workers*2)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				idx := counter.Add(1) - 1
				rec := kv.Record{
					Seq:   idx + 1,
					OpID:  fmt.Sprintf("%s-op-%08d", prefix, idx),
					Key:   fmt.Sprintf("%s-%08d", prefix, idx),
					Value: append([]byte(nil), val...),
				}
				t0 := time.Now()
				if _, err := c.Put(ctx, rec); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
				h.Record(time.Since(t0).Nanoseconds())
			}
		}()
	}
	t0 := time.Now()
	for i := 0; i < n; i++ {
		select {
		case jobs <- struct{}{}:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(t0)
	if firstErr != nil {
		return 0, h, firstErr
	}
	return float64(n) / elapsed.Seconds(), h, nil
}

// measureProxyPuts 并发经代理双写 n 条记录。
func measureProxyPuts(ctx context.Context, p *dual.Proxy, n, workers int, prefix string, valueSize int) (float64, *dual.Histogram, int64, error) {
	if workers <= 0 {
		workers = 16
	}
	val := make([]byte, valueSize)
	for i := range val {
		val[i] = byte('b' + (i % 26))
	}
	h := dual.NewHistogram()
	var counter atomic.Uint64
	jobs := make(chan struct{}, workers*2)
	var wg sync.WaitGroup
	var errors atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				idx := counter.Add(1) - 1
				key := fmt.Sprintf("%s-%08d", prefix, idx)
				opID := fmt.Sprintf("%s-op-%08d", prefix, idx)
				t0 := time.Now()
				if _, err := p.Write(ctx, key, append([]byte(nil), val...), opID); err != nil {
					errors.Add(1)
					continue
				}
				h.Record(time.Since(t0).Nanoseconds())
			}
		}()
	}
	t0 := time.Now()
	for i := 0; i < n; i++ {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(t0)
	return float64(n) / elapsed.Seconds(), h, errors.Load(), nil
}

// measureReads 并发对节点做随机点查，返回延迟直方图。
func measureReads(ctx context.Context, c *dual.TCPClient, samples, workers, keySpace int, prefix string, seed int64) *dual.Histogram {
	h := dual.NewHistogram()
	var counter atomic.Int64
	jobs := make(chan struct{}, workers*2)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := newRand(seed + int64(w))
			for range jobs {
				idx := rng.Intn(keySpace)
				key := fmt.Sprintf("%s-%08d", prefix, idx)
				t0 := time.Now()
				_, _, _ = c.Get(ctx, key)
				h.Record(time.Since(t0).Nanoseconds())
				counter.Add(1)
			}
		}()
	}
	for i := 0; i < samples; i++ {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	return h
}
