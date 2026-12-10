package truncate

import (
	"io"
	"sync"
	"sync/atomic"
	"time"

	"gofs/internal/model"
)

// Result 是一次 Truncate 的结果与记账。
type Result struct {
	OldSize int64
	NewSize int64
	// KeepBlocks 截断后保留的逻辑块数。
	KeepBlocks int
	// FreedBlocks 本次实际从块池清掉的物理块数（位图口径，精确）。
	FreedBlocks int
	// DroppedExtents 被删除的区间数；快速路径下 Free 调用次数应等于它。
	DroppedExtents int
	// TailZeroed 非对齐截断时是否对尾块做了陈旧字节清零。
	TailZeroed bool
	// Noop 目标大小与当前大小相同，没有任何回收。
	Noop bool
	// Elapsed 本次截断在引擎内花费的墙钟时间（含等待文件锁）。
	Elapsed time.Duration
}

// File 是带区间映射、并发控制与原子截断发布的文件模型。
//
// 一致性模型：size 与 exts 永远在同一把 f.mu 下一起替换。ReadAt 持读锁
// 遍历映射并读块；Truncate 持写锁完成“切布局 → 批量归还物理块 → 尾块清零
// → 发布新 size/exts”全过程。因此并发读要么看到截断前的完整布局，要么看到
// 截断后的新布局，不会读到改到一半的映射；被删块在发布前已不再被本文件
// 任何读路径引用（读路径与截断互斥），不会出现读到已释放块被复用的撕裂。
type File struct {
	mu    sync.RWMutex
	bs    int
	store BlockStore
	pool  BlockPool

	size int64
	exts []Extent // 按 Logical 升序、互不重叠；截断/写合并时整体替换

	gen            atomic.Uint64
	truncates      atomic.Int64
	freedBlocks    atomic.Int64
	tailZeroWrites atomic.Int64
	readCalls      atomic.Int64
	writeCalls     atomic.Int64
}

// NewFile 用初始大小与区间布局构造文件。布局会被校验并复制。
func NewFile(blockSize int, store BlockStore, pool BlockPool, size int64, exts []Extent) (*File, error) {
	if blockSize <= 0 || size < 0 || store == nil || pool == nil {
		return nil, model.ErrBadOption
	}
	layout, err := ValidateLayout(exts, size, blockSize)
	if err != nil {
		return nil, err
	}
	return &File{
		bs:    blockSize,
		store: store,
		pool:  pool,
		size:  size,
		exts:  layout,
	}, nil
}

// Size 返回当前文件大小。
func (f *File) Size() int64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.size
}

// BlockSize 返回块大小。
func (f *File) BlockSize() int { return f.bs }

// Generation 返回布局代次，每次成功截断（含扩大）加一。
func (f *File) Generation() uint64 { return f.gen.Load() }

// Layout 返回当前区间布局的副本。
func (f *File) Layout() []Extent {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]Extent(nil), f.exts...)
}

// Counters 是文件级累计计数快照。
type Counters struct {
	Truncates      int64
	FreedBlocks    int64
	TailZeroWrites int64
	ReadCalls      int64
	WriteCalls     int64
}

// Counters 返回累计计数。
func (f *File) Counters() Counters {
	return Counters{
		Truncates:      f.truncates.Load(),
		FreedBlocks:    f.freedBlocks.Load(),
		TailZeroWrites: f.tailZeroWrites.Load(),
		ReadCalls:      f.readCalls.Load(),
		WriteCalls:     f.writeCalls.Load(),
	}
}

// Accounting 在同一把读锁内取文件大小、映射块数与块池已用数，
// 供并发测试核对“布局块数 == 记账占用”这一不变量。
func (f *File) Accounting() (size int64, mappedBlocks, poolUsed int) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	size = f.size
	for _, e := range f.exts {
		mappedBlocks += e.Blocks
	}
	return size, mappedBlocks, f.pool.Used()
}

// ReadAt 按 io.ReaderAt 语义读取：off 越界（off>=size）返回 io.EOF；
// 请求区间超出文件尾时返回已读字节数与 io.EOF。映射空洞读零；
// 映射存在但块设备读失败时原样返回错误（不把损坏伪装成内容）。
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, model.ErrBadOption
	}
	f.readCalls.Add(1)
	f.mu.RLock()
	defer f.mu.RUnlock()

	size := f.size
	if off >= size {
		return 0, io.EOF
	}
	end := off + int64(len(p))
	if end > size {
		end = size
	}
	written := 0
	pos := off
	for pos < end {
		lb := int(pos / int64(f.bs))
		inBlock := int(pos % int64(f.bs))
		chunk := int64(f.bs) - int64(inBlock)
		if rem := end - pos; rem < chunk {
			chunk = rem
		}
		ci := int(chunk)
		e, ok := FindExtent(f.exts, lb)
		if !ok {
			// 稀疏空洞：返回零。
			for i := 0; i < ci; i++ {
				p[written+i] = 0
			}
		} else {
			phys := e.Physical + (lb - e.Logical)
			blk, err := f.store.Read(phys)
			if err != nil {
				return written, err
			}
			if len(blk) != f.bs {
				return written, model.ErrCorrupt
			}
			copy(p[written:written+ci], blk[inBlock:inBlock+ci])
		}
		written += ci
		pos += chunk
	}
	if written < len(p) {
		return written, io.EOF
	}
	return written, nil
}

// WriteAt 写入数据，必要时分配新块并做读-改-写（保留同块内未写字节），
// 写后合并相邻区间。超出当前大小的写入按稀疏扩展处理。
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, model.ErrBadOption
	}
	f.writeCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()

	if end := off + int64(len(p)); end > f.size {
		f.size = end
	}
	written := 0
	pos := off
	var added []Extent
	for pos < off+int64(len(p)) {
		lb := int(pos / int64(f.bs))
		inBlock := int(pos % int64(f.bs))
		chunk := int64(f.bs) - int64(inBlock)
		if rem := off + int64(len(p)) - pos; rem < chunk {
			chunk = rem
		}
		ci := int(chunk)
		e, covered := FindExtent(f.exts, lb)
		var phys int
		var blk []byte
		if covered {
			phys = e.Physical + (lb - e.Logical)
			b, err := f.store.Read(phys)
			if err != nil {
				return written, err
			}
			if len(b) != f.bs {
				return written, model.ErrCorrupt
			}
			blk = b
		} else {
			start, err := f.pool.Alloc(1)
			if err != nil {
				return written, err
			}
			phys = start
			blk = make([]byte, f.bs) // 新块初值全零
			added = append(added, Extent{Logical: lb, Physical: phys, Blocks: 1})
		}
		copy(blk[inBlock:inBlock+ci], p[written:written+ci])
		if err := f.store.Write(phys, blk); err != nil {
			return written, err
		}
		written += ci
		pos += chunk
	}
	if len(added) > 0 {
		f.exts = Coalesce(append(f.exts, added...))
	}
	return written, nil
}

// Truncate 把文件大小改为 newSize。
//
// 缩小：按区间切分，删除侧区间以 Extent 为单位批量归还块池（O(区间数) 次
// 元数据操作，不逐块做设备 I/O）；非块对齐时把保留尾块中 newSize 之后的
// 陈旧字节清零（一次读+一次写）；最后原子发布新布局与大小。
// 等长：空操作。扩大：稀疏扩展，只改大小，新区域读零。
func (f *File) Truncate(newSize int64) (Result, error) {
	if newSize < 0 {
		return Result{}, model.ErrBadOption
	}
	start := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()

	res := Result{OldSize: f.size, NewSize: newSize}
	if newSize == f.size {
		res.Noop = true
		res.Elapsed = time.Since(start)
		return res, nil
	}
	if newSize > f.size {
		// 扩大成稀疏文件：已有映射不变，未映射区域由 ReadAt 读零。
		f.size = newSize
		f.gen.Add(1)
		res.Elapsed = time.Since(start)
		return res, nil
	}

	cut, err := CutLayout(f.exts, f.size, newSize, f.bs)
	if err != nil {
		return Result{}, err
	}
	res.KeepBlocks = cut.KeepBlocks
	res.DroppedExtents = len(cut.Drop)
	for _, d := range cut.Drop {
		freed, err := f.pool.Free(d.Physical, d.Blocks)
		if err != nil {
			return Result{}, err
		}
		res.FreedBlocks += freed
	}

	if cut.TailLen > 0 {
		if e, ok := FindExtent(cut.Keep, cut.TailBlock); ok {
			phys := e.Physical + (cut.TailBlock - e.Logical)
			blk, err := f.store.Read(phys)
			if err != nil {
				return Result{}, err
			}
			if len(blk) != f.bs {
				return Result{}, model.ErrCorrupt
			}
			for i := cut.TailLen; i < f.bs; i++ {
				blk[i] = 0
			}
			if err := f.store.Write(phys, blk); err != nil {
				return Result{}, err
			}
			res.TailZeroed = true
			f.tailZeroWrites.Add(1)
		}
	}

	f.exts = cut.Keep
	f.size = newSize
	f.gen.Add(1)
	f.truncates.Add(1)
	f.freedBlocks.Add(int64(res.FreedBlocks))
	res.Elapsed = time.Since(start)
	return res, nil
}
