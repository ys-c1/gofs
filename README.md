# gofs

块设备文件系统骨架：块设备与校验、inode 表、redo 日志、目录解析、一致性检查。

| 包 | 职责 |
|---|---|
| `internal/model` | 共用类型与错误 |
| `internal/block` | 块设备接口与带校验的内存实现 |
| `internal/inode` | inode 分配、回收与引用计数 |
| `internal/journal` | redo 日志、提交与检查点 |
| `internal/dir` | 目录项与路径解析 |
| `internal/fsck` | 一致性扫描，输出孤儿与不一致 |

## 截断与空间回收（internal/truncate）

对应事故：8GB 文件截断到 1MB，旧实现只回收约 1.2GB（回收率 15%），6.8GB 仍被占用，
截断耗时 90 秒。硬性要求：回收率 ≥ 99%、耗时 ≤ 2 秒、内存 ≤ 200MB、截断期间读到的
内容一致、块边界截断不产生读不出来的半文件、并发截断时回收计数正确且读一致。

### 实现要点

- `layout.go`：`Extent{Logical, Physical, Blocks}` 区间映射与纯函数 `CutLayout`。
  切点按 `ceil(newSize/blockSize)` 落块：完全在切点前的区间整块保留，完全在后的整块
  释放，跨切点的区间拆成“保留前缀 + 释放后缀”，释放后缀的物理起点随保留块数后移。
  块对齐截断只产生整版块；非对齐截断保留含尾字节的完整块。
- `bitmap/range.go`：给位图增加 `SetRange/ClearRange/Size`，按 64 位字批量置清并返回
  实际变化位数。8GB/4K 的 195 万块只需要约 3 万字操作；截断以 Extent 为单位调用
  `BitmapPool.Free`，调用次数等于被删区间数（实测 3815 次），不是逐块两百万次。
- `pool.go`：`BlockPool` 接口与带互斥锁的 `BitmapPool`，`Alloc/Free/Used` 串行化，
  并发截断下“实际清位块数”由位图返回值记账，不凭区间长度估算。
- `file.go`：`File` 用一把 `sync.RWMutex` 保护 `size` 与 `exts` 的整体发布。
  `Truncate` 在写锁内完成切布局 → 批量归还 → 非对齐尾块读-改-写清零（一次读+一次写）
  → 原子替换布局与大小；`ReadAt` 持读锁走映射，空洞读零、映射存在但读失败明确报错。
  并发读要么看到截断前布局、要么看到截断后布局，不会看到改到一半的映射。
- `store.go`：`BlockStore` 接口与 `internal/block.Device` 结构兼容（`*block.Mem`
  可直接传入）；`SparseStore` 用 map 只物化保留前缀，8GB 场景的进程峰值内存约 9MiB；
  `CountingStore` 统计截断期间的数据块 I/O。
- `verify.go`：题面规模验收场景（十进制 8_000_000_000→1_000_000、4096 块、3815 个
  带间隔的 Extent、同池邻居文件），外加二进制对齐的 8GiB→1MiB 全规模边界场景、
  9 个边界用例、8 文件 × 32 读者的并发核对，输出六条闸门的中文报告与 JSON。

### 验收命令

```bash
# 一键跑六条硬性闸门（推荐；退出码 0 表示全部通过，报告写入 artifacts/truncate-verify.json）
go run ./cmd/truncverify
# 等价入口：
go run ./cmd/gofs truncate
make verify-truncate

# 截断模块全部测试（含 8GB 验收闸门、边界矩阵、三类并发测试）
go test -count=1 -v ./internal/truncate

# 全仓库测试与竞态检测
go test -count=1 ./...
go test -race -count=1 ./...
make test
make race
```

`cmd/gofs demo` 仍是骨架自带的最小演示（块设备读写 + inode 分配），行为不变。

本机实测（Go 1.26，16 核机器上与十余个并行任务共享负载）的一次 `truncverify` 结果：

| 闸门 | 判据 | 实测 |
|---|---|---|
| 回收率 | ≥ 99% | 99.9875%（按 /8GB 口径），切分精确口径 100.000000%，释放 1,952,880 块 / 7,998,996,480 字节 |
| 耗时 | ≤ 2s | Truncate 墙钟约 0.5ms（事故对照模型逐块单价 46µs/块 × 195 万块 ≈ 90s） |
| 内存 | ≤ 200MB | 验收进程 VmHWM 约 8–9 MiB；8GB 场景元数据估算约 1.3 MiB |
| 块边界 | 保留区间逐字节可读 | 9 个边界用例全过；8GiB→1MiB（2,097,152→256 块）全量 1MiB 前缀逐字节校验通过 |
| 截断期间读一致 | 并发读零失败 | 3,840 次并发块读与确定性预言机全部一致，0 失败 |
| 并发回收计数 | 位图计数精确 | 8 文件并发截断后池已用 2048 == 8×256；同目标重复截断全部 noop，不重复回收 |

这些数字由 `internal/truncate/acceptance_test.go` 与 `concurrency_test.go` 在每次
`go test` 时重新测量和断言，不是写死的常量；`go test -race` 全仓库通过。
