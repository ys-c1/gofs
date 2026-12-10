package reserve

import (
	"sort"
	"sync"
	"time"

	"gofs/internal/model"
)

// SpaceReport 是 Manager 视角的一致空间报告：记账层（Pool）与内容存储
// （实际落了多少字节）在同一把读写锁内读取，二者必须始终相等。
type SpaceReport struct {
	Snapshot
	StoredBytes int64 `json:"storedBytes"` // 内容存储中全部键的载荷字节和
}

// Manager 是“预留感知”的写入管理器：把两级空间准入（Pool）和一份
// 键值内容存储绑在一起，提供完整的写入—读取—删除路径。
//
// 设计要点：
//   - 每次 Write 先在 Manager 写锁内通过 Pool.Replace 做原子准入与记账，
//     再写入内容副本；准入失败则不产生任何存储与记账变化；
//   - 同键覆写按新旧大小的净增量准入，边界上不会误拒；
//   - Read 返回载荷副本，调用方修改不影响存储，配合并发写入可做
//     严格的写入后读取一致性校验；
//   - 全部状态由 sync.RWMutex 保护，可并发使用；Write 的端到端耗时
//     （含等锁）记入 Stats，热路径上没有任何 I/O 或阻塞操作。
type Manager struct {
	pool  *Pool
	mu    sync.RWMutex
	data  map[string][]byte
	bytes int64 // = sum(len(data[k]))，与 pool.Used() 恒等
	stats *Stats
}

// NewManager 建管理器，total 为容量、reserve 为紧急预留量。
func NewManager(total, reserve int64) (*Manager, error) {
	p, err := New(total, reserve)
	if err != nil {
		return nil, err
	}
	return &Manager{
		pool:  p,
		data:  make(map[string][]byte),
		stats: NewStats(),
	}, nil
}

// Pool 返回底层记账池（可直接做纯空间演练）。
func (m *Manager) Pool() *Pool { return m.pool }

// Stats 返回统计器。
func (m *Manager) Stats() *Stats { return m.stats }

// Total 返回容量。
func (m *Manager) Total() int64 { return m.pool.Total() }

// Write 写入一个键值。critical=false 为普通写入，绝不动用预留；
// critical=true 为紧急写入，可使用预留池。
// 成功时保存 payload 的副本，之后调用方复用/修改 payload 不影响存储。
func (m *Manager) Write(key string, payload []byte, critical bool) error {
	if key == "" || len(payload) == 0 {
		return model.ErrBadOption
	}
	start := time.Now()
	newN := int64(len(payload))

	m.mu.Lock()
	old := m.data[key]
	oldN := int64(len(old))
	// 准入+记账与内容更新在同一临界区：并发观测者要么看到整笔写入，
	// 要么看不到，不会出现“记账已变、内容未变”的中间态。
	if err := m.pool.Replace(oldN, newN, critical); err != nil {
		m.mu.Unlock()
		m.stats.RecordReject(critical, time.Since(start))
		return err
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	m.data[key] = cp
	m.bytes += newN - oldN
	m.mu.Unlock()

	m.stats.RecordWrite(critical, newN, time.Since(start))
	return nil
}

// Read 读取键的值，返回副本；键不存在返回 model.ErrNotFound。
func (m *Manager) Read(key string) ([]byte, error) {
	m.mu.RLock()
	v, ok := m.data[key]
	if !ok {
		m.mu.RUnlock()
		m.stats.RecordRead(false)
		return nil, model.ErrNotFound
	}
	out := make([]byte, len(v))
	copy(out, v)
	m.mu.RUnlock()
	m.stats.RecordRead(true)
	return out, nil
}

// Delete 删除键并归还其占用空间；返回键是否存在。
func (m *Manager) Delete(key string) bool {
	m.mu.Lock()
	v, ok := m.data[key]
	if !ok {
		m.mu.Unlock()
		m.stats.RecordDelete(false)
		return false
	}
	n := int64(len(v))
	m.pool.Release(n)
	delete(m.data, key)
	m.bytes -= n
	m.mu.Unlock()
	m.stats.RecordDelete(true)
	return true
}

// Len 返回当前键数量。
func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.data)
}

// Keys 返回全部键的有序副本（便于确定性审计）。
func (m *Manager) Keys() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.data))
	for k := range m.data {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// StoredBytes 返回内容存储的载荷字节总量。
func (m *Manager) StoredBytes() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.bytes
}

// Snapshot 返回一致空间报告（记账与内容字节在同一把锁内读取）。
func (m *Manager) Snapshot() SpaceReport {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return SpaceReport{
		Snapshot:    m.pool.Snapshot(),
		StoredBytes: m.bytes,
	}
}

// Verify 校验记账与内容存储一致：Pool.Used 必须等于全部载荷字节和。
// 长期运行/并发压测后调用，任何漂移都说明记账或删除路径有 bug。
func (m *Manager) Verify() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.pool.Used() != m.bytes {
		return model.ErrCorrupt
	}
	var sum int64
	for _, v := range m.data {
		sum += int64(len(v))
	}
	if sum != m.bytes {
		return model.ErrCorrupt
	}
	return nil
}
