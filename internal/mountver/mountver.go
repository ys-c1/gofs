// Package mountver 做多版本镜像的快速挂载：v2/v3 都可挂载、错误可分类、
// 读取有界、并发安全，并保证版本边界上长期运行不退化。
package mountver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sync"
	"time"
)

// 版本与常量。
const (
	Magic        uint32 = 0x474F4653 // "GOFS"
	Version2     int    = 2
	Version3     int    = 3
	headerLen           = 40
	minBlockSize        = 64
	rootBlock           = 1
	// DefaultBudget 是默认挂载时限：要求总耗时不超过 3 秒。
	DefaultBudget = 3 * time.Second
)

// Device 是挂载所依赖的块设备，只要求按块读。
type Device interface {
	Read(bno int) ([]byte, error)
}

// Block 是归一化后的超级块，两个版本看到同一份视图。
type Block struct {
	Magic      uint32
	Version    int
	BlockSize  int
	Total      int64
	Free       int64
	MetaBlocks int64 // 元数据占用的逻辑块数
	Features   uint32
}

// 可区分的错误类别：每个失败原因都有独立哨兵，调用方用 errors.Is 判别。
var (
	ErrBadMagic   = errors.New("超级块魔数不匹配")
	ErrChecksum   = errors.New("超级块校验和错误")
	ErrVersionOld = errors.New("镜像版本过旧，不受支持")
	ErrVersionNew = errors.New("镜像版本过新，无法挂载")
	ErrRange      = errors.New("超级块字段越界")
	ErrIO         = errors.New("读取块设备失败")
	ErrTimeout    = errors.New("挂载超时")
	ErrNotMounted = errors.New("挂载句柄已关闭")
)

// Error 携带现场，便于日志区分是哪块、哪个版本出错。
type Error struct {
	Cause   error
	Block   int
	Version int
	Detail  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("mountver: %s（块=%d 版本=%d）: %s", e.Cause, e.Block, e.Version, e.Detail)
}

func (e *Error) Unwrap() error { return e.Cause }

func fail(cause error, bno, version int, detail string) error {
	return &Error{Cause: cause, Block: bno, Version: version, Detail: detail}
}

// Encode 把超级块写进定长头部，尾部带 crc32 校验。
func Encode(sb Block) []byte {
	buf := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(buf[0:4], sb.Magic)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(sb.Version))
	binary.LittleEndian.PutUint32(buf[8:12], uint32(sb.BlockSize))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(sb.Total))
	binary.LittleEndian.PutUint64(buf[20:28], uint64(sb.Free))
	binary.LittleEndian.PutUint32(buf[28:32], sb.Features)
	binary.LittleEndian.PutUint32(buf[36:40], crc32.ChecksumIEEE(buf[:36]))
	return buf
}

// Decode 解析并严格分类校验超级块，失败返回带类别的 *Error。
func Decode(raw []byte) (Block, error) {
	if len(raw) < headerLen {
		return Block{}, fail(ErrRange, 0, 0, "块长小于超级块头部")
	}
	sb := Block{
		Magic:     binary.LittleEndian.Uint32(raw[0:4]),
		Version:   int(binary.LittleEndian.Uint32(raw[4:8])),
		BlockSize: int(binary.LittleEndian.Uint32(raw[8:12])),
		Total:     int64(binary.LittleEndian.Uint64(raw[12:20])),
		Free:      int64(binary.LittleEndian.Uint64(raw[20:28])),
		Features:  binary.LittleEndian.Uint32(raw[28:32]),
	}
	want := binary.LittleEndian.Uint32(raw[36:40])
	// 魔数优先：先确认是不是本文件系统的镜像。
	if sb.Magic != Magic {
		return Block{}, fail(ErrBadMagic, 0, sb.Version, "魔数不匹配")
	}
	// 再确认完整性，损坏的数据不参与后续判定。
	if crc32.ChecksumIEEE(raw[:36]) != want {
		return Block{}, fail(ErrChecksum, 0, sb.Version, "crc32 不一致")
	}
	// 字段自洽性先于版本判定，避免拿越界版本误导调用方。
	if sb.BlockSize < minBlockSize || sb.Total <= 0 || sb.Free < 0 || sb.Free > sb.Total {
		return Block{}, fail(ErrRange, 0, sb.Version, "块长/容量/空闲数越界")
	}
	switch {
	case sb.Version < Version2:
		return Block{}, fail(ErrVersionOld, 0, sb.Version, "仅支持 v2 与 v3")
	case sb.Version > Version3:
		return Block{}, fail(ErrVersionNew, 0, sb.Version, "仅支持 v2 与 v3")
	}
	sb.MetaBlocks = metaBlocks(sb.Version)
	return sb, nil
}

// metaBlocks 是该版本元数据固定占用的逻辑块数。
// v2：超级块 + 根 inode；v3：再增加一块特性块。
func metaBlocks(version int) int64 {
	if version == Version3 {
		return 3
	}
	return 2
}

// EffectiveFeatures 归一化特性位：v2 没有特性块，按零值处理。
func EffectiveFeatures(sb Block) uint32 {
	if sb.Version == Version2 {
		return 0
	}
	return sb.Features
}

// Mounter 并发安全地挂载镜像，并统计活动挂载数。
type Mounter struct {
	mu     sync.Mutex
	budget time.Duration
	active int
	total  int
}

// Config 是挂载器配置。
type Config struct {
	// Budget 为单次挂载的时限上限，<=0 时用 DefaultBudget（3 秒）。
	Budget time.Duration
}

// New 建挂载器。
func New(cfg Config) *Mounter {
	b := cfg.Budget
	if b <= 0 {
		b = DefaultBudget
	}
	return &Mounter{budget: b}
}

// Active 返回当前活动挂载数，长期运行后应能回到 0，不泄漏。
func (m *Mounter) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Total 返回累计成功挂载次数。
func (m *Mounter) Total() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

// readBlock 是有界 I/O：设备卡住时按预算返回 ErrTimeout，
// 正常路径只读一次，避免旧实现的全量扫描（40 秒来源）。
func (m *Mounter) readBlock(ctx context.Context, dev Device, bno int) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1) // 缓冲为 1：超时后设备 goroutine 也不会泄漏悬挂
	go func() {
		data, err := dev.Read(bno)
		ch <- result{data, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, fail(ErrIO, bno, 0, r.err.Error())
		}
		return r.data, nil
	case <-ctx.Done():
		return nil, fail(ErrTimeout, bno, 0, "读取超过挂载预算")
	}
}

// Mount 校验并挂载设备。只读固定的超级块与根 inode，I/O 次数有界，
// 因此耗时由挂载预算而不是镜像容量决定。
func (m *Mounter) Mount(ctx context.Context, dev Device) (*Handle, error) {
	ctx, cancel := context.WithTimeout(ctx, m.budget)
	defer cancel()

	raw, err := m.readBlock(ctx, dev, 0)
	if err != nil {
		return nil, err
	}
	sb, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	// 根 inode 必须可读：它是挂载后读取一致性的入口。
	root, err := m.readBlock(ctx, dev, rootBlock)
	if err != nil {
		return nil, err
	}
	if len(root) < sb.BlockSize {
		return nil, fail(ErrRange, rootBlock, sb.Version, "根 inode 块长不足")
	}

	h := &Handle{
		dev: dev,
		sb:  sb,
		// 两个版本对外呈现同一份逻辑空间：块 0、1 固定，v3 多出的
		// 特性块对调用方透明，逻辑块号从 metaBlocks 开始。
		logicalBase: metaBlocks(sb.Version),
		root:        append([]byte(nil), root...),
	}
	m.mu.Lock()
	m.active++
	m.total++
	m.mu.Unlock()
	return h, nil
}

// Handle 是一次成功挂载的只读句柄，可被多 goroutine 并发读取。
type Handle struct {
	dev         Device
	mu          sync.RWMutex
	sb          Block
	logicalBase int64
	root        []byte
	closed      bool
}

// Superblock 返回归一化超级块视图。
func (h *Handle) Superblock() Block { return h.sb }

// Root 返回挂载时读入的根 inode 副本。
func (h *Handle) Root() []byte {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]byte(nil), h.root...)
}

// Read 按逻辑块号读取。逻辑空间对 v2/v3 一致：同一镜像内容，
// 不论版本如何，挂载后读到的字节都相同。
func (h *Handle) Read(bno int64) ([]byte, error) {
	if bno < 0 {
		return nil, fail(ErrRange, int(bno), h.sb.Version, "逻辑块号为负")
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return nil, fail(ErrNotMounted, 0, h.sb.Version, "句柄已关闭")
	}
	phys := bno + h.logicalBase
	if phys >= h.sb.Total {
		return nil, fail(ErrRange, int(phys), h.sb.Version, "逻辑块号超出容量")
	}
	data, err := h.dev.Read(int(phys))
	if err != nil {
		return nil, fail(ErrIO, int(phys), h.sb.Version, err.Error())
	}
	return data, nil
}

// Close 关闭句柄并释放活动挂载计数，重复关闭返回 ErrNotMounted。
func (h *Handle) Close(mounter *Mounter) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return fail(ErrNotMounted, 0, h.sb.Version, "重复关闭")
	}
	h.closed = true
	h.mu.Unlock()

	if mounter != nil {
		mounter.mu.Lock()
		mounter.active--
		if mounter.active < 0 {
			mounter.active = 0
		}
		mounter.mu.Unlock()
	}
	return nil
}
