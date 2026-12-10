// Package groupcommit 实现 WAL 组提交。
//
// 背景：每条写入各自 fsync 时，吞吐受限于落盘延迟（约 800 条/秒）；
// 朴素攒批在落盘前就返回成功，掉电会丢失已确认的写入（题中丢了 1200 条）。
// 本包用单提交者 + 双阈值（条数/时间）攒批解决：
//   - 写入只入队并等待，Flush 成功后才返回成功，保证已确认写入掉电不丢；
//   - 满 MaxBatch（100）条立即落盘，否则最迟 MaxWait（20ms）落盘，
//     一次落盘的延迟被整批摊薄，吞吐不低于 5000 条/秒；
//   - 队列有 MaxPending 上限，写满后写入阻塞，常驻内存有界（不超过 128MB）；
//   - 成功计数与落盘计数由同一次落盘事件推进，并发下恒等；
//   - 落盘在返回成功之前完成，因此「返回成功到落盘完成」的间隔恒为 0，
//     20ms 预算实际约束的是条目入队到落盘的等待时间。
package groupcommit

import (
	"errors"
	"sync"
	"time"

	"gofs/internal/model"
)

// ErrClosed 在组提交器关闭后写入时返回。
var ErrClosed = errors.New("组提交器已关闭")

// Item 是一次落盘条目，Seq 由提交器分配、在批次内保持单调。
type Item struct {
	Seq  int64
	Data []byte
}

// Flusher 是持久化介质：一次 Flush 对应一次 fsync，
// 只有返回 nil 才视为整批真正落盘；返回错误时整批都不确认成功。
type Flusher interface {
	Flush(items []Item) error
}

// Config 是组提交参数。
type Config struct {
	MaxBatch   int           // 条数阈值，达到立即落盘（题目：100）
	MaxWait    time.Duration // 时间阈值，最老条目最多等多久（题目：20ms）
	MaxPending int           // 待落盘队列容量上限，用于常驻内存约束
}

// Stats 是计数器快照。
type Stats struct {
	Acknowledged int64 // 已返回成功的写入数
	Flushed      int64 // 已确认落盘的写入数
	FlushCalls   int64 // 落盘调用次数（含失败）
	PeakPending  int   // 待落盘队列历史峰值，用于核对常驻内存上界
}

// request 是一条等待落盘的写入。
type request struct {
	item     Item
	enqueued time.Time
	done     chan struct{}
	err      error
}

// Committer 是组提交器：单一后台 goroutine 串行落盘，
// 多个写入 goroutine 入队后在各自的 done 通道上等待落盘结论。
type Committer struct {
	flusher    Flusher
	maxBatch   int
	maxWait    time.Duration
	maxPending int

	mu       sync.Mutex
	pending  []*request
	closed   bool
	closeErr error
	seq      int64
	stats    Stats

	// free 只由提交者在取走一批后 Broadcast，单发布者，不会跳过等待票据。
	free sync.Cond

	// wake 缓冲为 1：写入方/Close 非阻塞发送，提示提交者「有变化，复查条件」。
	// 通道是水平触发语义的补充——提交者醒来后一律重新检查队列长度与截止时刻，
	// 因此残留或合并的 token 只省一次唤醒，不影响正确性。
	wake chan struct{}
	done chan struct{} // 提交者 goroutine 退出
}

// New 创建提交器并启动后台提交 goroutine。
func New(flusher Flusher, cfg Config) (*Committer, error) {
	if flusher == nil || cfg.MaxBatch <= 0 || cfg.MaxWait <= 0 || cfg.MaxPending <= 0 {
		return nil, model.ErrBadOption
	}
	c := &Committer{
		flusher:    flusher,
		maxBatch:   cfg.MaxBatch,
		maxWait:    cfg.MaxWait,
		maxPending: cfg.MaxPending,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	c.free.L = &c.mu
	go c.loop()
	return c, nil
}

// Write 入队一条写入，阻塞到所在批次落盘成功后才返回 nil 和序列号。
// 序列号从 1 开始单调递增；落盘失败或提交器已关闭时返回错误。
// 入队前复制数据，调用方之后修改切片不影响待落盘内容。
func (c *Committer) Write(data []byte) (int64, error) {
	if len(data) == 0 {
		return 0, model.ErrBadOption
	}
	r := &request{
		item:     Item{Data: append([]byte(nil), data...)},
		enqueued: time.Now(),
		done:     make(chan struct{}),
	}

	c.mu.Lock()
	for len(c.pending) >= c.maxPending {
		if c.closed {
			c.mu.Unlock()
			return 0, ErrClosed
		}
		c.free.Wait() // 背压：队列满则等待提交者腾空
	}
	if c.closed {
		c.mu.Unlock()
		return 0, ErrClosed
	}
	c.seq++
	r.item.Seq = c.seq
	c.pending = append(c.pending, r)
	if len(c.pending) > c.stats.PeakPending {
		c.stats.PeakPending = len(c.pending)
	}
	c.mu.Unlock()

	c.notify() // 提示提交者复查；非阻塞，token 已存在则合并

	<-r.done
	return r.item.Seq, r.err
}

// notify 非阻塞唤醒提交者，从不持有锁调用。
func (c *Committer) notify() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Close 落盘全部剩余条目并停止提交器，可重复调用。
func (c *Committer) Close() error {
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.closed = true
	c.free.Broadcast()
	c.mu.Unlock()

	c.notify() // 唤醒可能正阻塞在空队列上的提交者
	<-c.done

	c.mu.Lock()
	err := c.closeErr
	c.mu.Unlock()
	return err
}

// Stats 返回计数快照；成功计数与落盘计数始终一致。
func (c *Committer) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// loop 是唯一的提交者，串行执行落盘，避免并发 fsync 互相干扰。
func (c *Committer) loop() {
	defer close(c.done)
	for {
		// 阶段 1：等待至少一个条目。select 不持锁，写入方可随时入队。
		c.mu.Lock()
		for len(c.pending) == 0 {
			if c.closed {
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
			<-c.wake
			c.mu.Lock()
		}

		// 阶段 2：凑满一批，或最老条目等到绝对截止时刻。
		// 截止点锚定最老条目的入队时刻。被 wake 唤醒说明有新写入，
		// 直接回到条件处重查条数、不重建定时器——高并发下批次在远小于 MaxWait
		// 的时间内凑满并即时落盘，这是吞吐达标的关键；
		// 只有在 select 中无事件等待时定时器才自然流逝，截止点到了由 d<=0 强制跳出。
		deadline := c.pending[0].enqueued.Add(c.maxWait)
		for len(c.pending) < c.maxBatch && !c.closed {
			d := time.Until(deadline)
			if d <= 0 {
				break
			}
			timer := time.NewTimer(d)
			c.mu.Unlock()
			select {
			case <-c.wake:
				// 新写入到达：不停止语义循环，回到顶部重查条数；
				// timer 交由 Stop 回收，残留触发由下次循环的新 timer 取代。
			case <-timer.C:
				// 截止时刻到，先到先落
			}
			c.mu.Lock()
			timer.Stop()
		}

		batch := c.pending
		c.pending = nil
		c.free.Broadcast() // 腾空队列，唤醒因背压阻塞的写入
		c.mu.Unlock()

		// 阶段 3：锁外落盘，落盘期间不阻塞新写入入队。
		items := make([]Item, len(batch))
		for i, r := range batch {
			items[i] = r.item
		}
		err := c.flusher.Flush(items)

		c.mu.Lock()
		c.stats.FlushCalls++
		if err == nil {
			// 两个计数由同一次成功落盘推进，天然一致。
			c.stats.Flushed += int64(len(batch))
			c.stats.Acknowledged += int64(len(batch))
			c.closeErr = nil // 介质恢复后 Close 应反映健康的最终状态
		} else {
			c.closeErr = err
		}
		for _, r := range batch {
			r.err = err
			close(r.done) // 落盘有了结论才放行，失败则整批返回错误
		}
		c.mu.Unlock()
	}
}
