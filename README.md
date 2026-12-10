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

## 空洞文件空间统计与回收（internal/sparse）

对应事故：8GB 空洞文件被统计成占用 8GB，空间告警误报；删除后统计仍显示 8GB，
回收失败率 100%。

**根因**：占用取的是“映射口径” `ceil(size/blockSize)×blockSize`（或干脆是逻辑
大小），空洞也被算成占用；删除路径只摘目录项，没有在同一时刻把占用台账减掉。

**修法**：把逻辑大小与物理占用彻底分开——逻辑大小只用于读写边界与空洞比例，
占用、配额、告警一律取区间并集（重叠去重）后的物理字节；删除在同一把写锁内把
布局、占用与版本号一起原子发布。

### 实现要点

- `interval.go` 语义（在 `sparse.go`）：`Used` 对区间求并集，重叠/相接只计一次，
  非法区间忽略；`Merge` 保证布局长期有序不相接；`Cut`/`Subtract` 支撑截断与回收。
- `File`：`Logical/Extents/Used/Version` 只在一把 `sync.RWMutex` 写锁下整体替换，
  `Used` 恒等于 `Used(Extents)`；`View` 读锁整体复制，并发读拿不到“布局已删、
  占用未减”的中间态。
- `System`：按路径登记文件；`Delete` 在系统写锁内摘除文件并同步回收占用，
  返回回收字节数；`Usage` 读路径 O(文件数) 取缓存，无设备 I/O；`Verify/Recompute`
  用区间重算对拍缓存，防止写路径漏更新。
- `Reclaimer`：快照/硬链接等延迟回收路径的时限不大于 5s（`NewReclaimer` 拒绝
  更长时限），`Due` 在到点的那次轮询必返回区间。
- `internal/bitmap/range.go`：`SetRange/ClearRange` 按 64 位字批量置清并返回实际
  变化位数；回收计数以返回值为权威口径，重复/并发归还同一区间不会把已用数减成负数。

### 硬性要求 → 保证

| 要求 | 保证 |
|---|---|
| 占用与真实一致 | 区间并集口径；`Used == Used(Extents)` 恒成立，`Verify` 可对拍 |
| 删除后 5 秒内回收 | 同步路径删除即归零；延迟路径时限 ≤5s 且到点必回收 |
| 统计耗时 ≤10ms | 读路径取写路径维护好的缓存，O(文件数)/O(区间数)，无设备 I/O |
| 读到的一致 | 大小/占用/布局/版本号在同一份 `View` 中原子发布 |
| 0.95 空洞比例边界长稳 | 区间运算全 `int64` 带溢出保护，长期写删不漂移、不累积、不为负 |
| 并发删除计数正确 | 位图批量清位返回实际释放数；删除在写锁内摘除；`Race` 全绿 |

### 验收命令

```bash
# 六条硬性闸门一键验收（退出码 0 表示全部通过；报告写入 artifacts/sparse-verify.json）
go run ./cmd/sparsecheck
make verify-sparse

# 空洞统计 + 位图区间模块全部测试（含验收闸门、并发与对拍）
go test -count=1 -v ./internal/sparse ./internal/bitmap
make test-sparse

# 全仓库测试与竞态检测
make test
make race
```

