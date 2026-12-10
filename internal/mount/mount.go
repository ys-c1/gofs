// Package mount 管理挂载参数与只读切换。
//
// 只读切换的语义对应以下事故：300 个未完成写时切只读仍然“成功”，
// 随后 120 条写入失败，且失败错误与真正只读状态下的拒绝无法区分。
// 这里的实现保证：
//
//  1. 有未完成写时绝不提交只读。Remount 立即拒绝；SwitchReadOnly 最多
//     等待 MaxSwitch（1 秒）让未完成写收尾，仍未清空则拒绝，状态保持可写。
//  2. 已受理的写不会因为切换而失败：只读只在未完成写计数为 0 时提交，
//     切换期间新到的写照常受理并计入计数，收尾完成后才提交。
//  3. 错误可区分：真正只读挂载上的写返回 model.ErrReadOnly；因为有未完成
//     写而拒绝切换返回 model.ErrInUse。
//  4. 读在任何状态下都放行；切换不会让已提交的写对读不可见。
//  5. 计数精确且并发安全：租约式写（AcquireWrite/Lease.End）幂等收尾；
//     聚合式 TrackWrite/DoneWrite 只作用于自己的计数，无法伪造租约写的
//     清零；任何下溢/溢出只记账（AccountingErrors），不会让切换误判为
//     “没有未完成写”，长期运行不退化。
package mount

import (
	"math"
	"sync"
	"time"

	"gofs/internal/model"
)

// MaxSwitch 是只读切换允许等待未完成写清空的时间硬上限。
const MaxSwitch = time.Second

// Options 是挂载选项。
type Options struct {
	ReadOnly bool
	Sync     bool
	UID      int
}

// State 是挂载状态，可被并发使用。
type State struct {
	mu sync.Mutex
	// wake 用于唤醒等待未完成写清空的切换者；容量 1，信号可合并。
	wake chan struct{}

	mounted bool
	opts    Options

	// manual 是 TrackWrite/DoneWrite 维护的聚合计数。
	manual int64
	// leases 是 AcquireWrite 发放、尚未 End 的写租约数。
	leases int64
	// switching 表示一次优雅只读切换正在等待清空。
	switching bool
	// anomalies 记录下溢、超额完成与饱和等计数异常。
	anomalies uint64
}

// Mount 挂载，已挂载返回错误。
func (s *State) Mount(o Options) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mounted {
		return model.ErrBadOption
	}
	if o.UID < 0 {
		return model.ErrBadOption
	}
	s.mounted = true
	s.opts = o
	return nil
}

// Remount 变更选项。切只读采用严格语义：只要存在未完成写就立即拒绝，
// 不做任何等待，返回与真正只读错误不同的 model.ErrInUse，且状态不变。
func (s *State) Remount(o Options) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return model.ErrNotFound
	}
	if s.switching {
		// 正在切换只读时拒绝任何选项变更，避免与提交动作互相覆盖。
		return model.ErrInUse
	}
	if o.ReadOnly && !s.opts.ReadOnly && s.pendingLocked() != 0 {
		return model.ErrInUse
	}
	s.opts = o
	return nil
}

// SwitchReadOnly 优雅地切到只读：等待未完成写自然收尾，清空后提交。
//
// timeout 是调用方愿意等待的时间，超过 MaxSwitch 会被截断到 1 秒，
// 负数按 0 处理（即与 Remount 一样的立即检查）。
// 到期限时仍有未完成写，返回 model.ErrInUse，挂载保持可写，等待中的写
// 不受影响；清空则返回 nil，此后写入返回 model.ErrReadOnly。
func (s *State) SwitchReadOnly(timeout time.Duration) error {
	if timeout < 0 {
		timeout = 0
	}
	if timeout > MaxSwitch {
		timeout = MaxSwitch
	}
	deadline := time.Now().Add(timeout)

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return model.ErrNotFound
	}
	if s.opts.ReadOnly {
		return nil
	}
	if s.switching {
		// 同一时刻只允许一个切换流程；其余调用被视为“有未完成写/正忙”。
		return model.ErrInUse
	}
	s.switching = true
	for s.pendingLocked() != 0 {
		remain := time.Until(deadline)
		if remain <= 0 {
			s.switching = false
			return model.ErrInUse
		}
		// 每次等待都订阅当前代际的唤醒通道；被唤醒时该通道已关闭，
		// 下一轮会拿到新通道，不会因关闭的通道永远就绪而空转。
		ch := s.ensureWakeLocked()
		s.waitLocked(ch, remain)
	}
	s.opts.ReadOnly = true
	s.switching = false
	return nil
}

// AcquireWrite 申请一次写许可。租约必须调用 End 收尾；租约未结束时
// 未完成写计数为正，只读切换会被拒绝。
//
// 真正只读挂载返回 model.ErrReadOnly；未挂载返回 model.ErrNotFound。
// 切换进行中的写照常受理，因此不会因切换而失败。
func (s *State) AcquireWrite() (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mounted {
		return nil, model.ErrNotFound
	}
	if s.opts.ReadOnly {
		return nil, model.ErrReadOnly
	}
	if s.leases == math.MaxInt64 {
		s.anomalies++
		return nil, model.ErrInUse
	}
	s.leases++
	return &Lease{s: s}, nil
}

// Write 在一次写许可内执行 fn。只读或未挂载时 fn 不会被执行。
func (s *State) Write(fn func() error) error {
	lease, err := s.AcquireWrite()
	if err != nil {
		return err
	}
	defer lease.End()
	return lease.Do(fn)
}

// Read 执行一次读。读在所有状态（可写、切换中、只读）都放行，
// 因此切换不会造成读失败或读到被拒绝的中间状态。
func (s *State) Read(fn func() error) error {
	s.mu.Lock()
	mounted := s.mounted
	s.mu.Unlock()
	if !mounted {
		return model.ErrNotFound
	}
	if fn == nil {
		return nil
	}
	return fn()
}

// Lease 是一次已受理的写。End 幂等，重复调用只减一次计数。
type Lease struct {
	s    *State
	once sync.Once
}

// Do 执行写的内容。
func (l *Lease) Do(fn func() error) error {
	if l == nil || l.s == nil {
		return model.ErrBadOption
	}
	if fn == nil {
		return nil
	}
	return fn()
}

// End 结束写租约。
func (l *Lease) End() {
	if l == nil || l.s == nil {
		return
	}
	l.once.Do(func() {
		s := l.s
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.leases > 0 {
			s.leases--
			if s.pendingLocked() == 0 {
				s.wakeLocked()
			}
			return
		}
		// 重复结束或未持有的租约：只记账，绝不下溢。
		s.anomalies++
	})
}

// TrackWrite 记录聚合式未完成写。n <= 0 被忽略。
func (s *State) TrackWrite(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	add := int64(n)
	if add > math.MaxInt64-s.manual {
		s.manual = math.MaxInt64
		s.anomalies++
		return
	}
	s.manual += add
}

// DoneWrite 减少聚合式未完成写。超出部分只记账，不下溢，也不影响
// 租约式计数——因此错误的 DoneWrite 无法把仍有租约的挂载伪装成已清空。
func (s *State) DoneWrite(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completeLocked(int64(n))
}

func (s *State) completeLocked(n int64) {
	if n <= 0 {
		return
	}
	if n > s.manual {
		s.anomalies += uint64(n - s.manual)
		n = s.manual
	}
	if n == 0 {
		return
	}
	before := s.pendingLocked()
	s.manual -= n
	if before != 0 && s.pendingLocked() == 0 {
		s.wakeLocked()
	}
}

// pendingLocked 返回精确的未完成写计数；相加溢出时饱和。
func (s *State) pendingLocked() int64 {
	if s.leases > math.MaxInt64-s.manual {
		return math.MaxInt64
	}
	return s.leases + s.manual
}

func (s *State) ensureWakeLocked() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return s.wake
}

// wakeLocked 广播唤醒全部等待者：关闭当前通道后换新，等待者会看到
// 已关闭的旧通道而立即返回，不会漏掉唤醒。
func (s *State) wakeLocked() {
	if s.wake == nil {
		return
	}
	close(s.wake)
	s.wake = nil
}

// waitLocked 释放锁等待唤醒或超时，然后重新加锁。调用时持有 s.mu。
func (s *State) waitLocked(ch chan struct{}, d time.Duration) {
	s.mu.Unlock()
	t := time.NewTimer(d)
	select {
	case <-ch:
		t.Stop()
	case <-t.C:
	}
	s.mu.Lock()
}

// Options 返回当前选项。
func (s *State) Options() Options {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts
}

// Mounted 报告是否已挂载。
func (s *State) Mounted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mounted
}

// Pending 返回未完成写计数（聚合式与租约式之和）。
func (s *State) Pending() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked()
}

// AccountingErrors 返回累计的计数异常次数（超额完成、重复结束、饱和）。
// 这些异常永远不会让未完成写计数变小到伪造出“可切换只读”的状态。
func (s *State) AccountingErrors() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.anomalies
}
