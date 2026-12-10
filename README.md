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
| `internal/bitmap` | 块位图：打包存储、多级汇总位、原子分配 |
| `internal/bitmapfault` | 故障注入：重复分配的复现与统计 |

## 块位图（`internal/bitmap`）

事故形态：空闲块查找逐位扫描 40 万个位，分配耗时 0.3ms → 12ms；位图按块
记账占用 48MB。并发分配同一段空闲区时出现重复分配。

改法：

- **存储打包**：每块 1 位、按 64 位字打包，约 0.127 字节/块（数据位 +
  各级“整组已满”汇总位）。40 万块约 50KB，8MB 预算可覆盖约 6300 万块。
- **查找跳组**：多级汇总位记录“某组 64 个字是否全部占满”，查找以组为
  单位跳过，只在与空闲起点相邻的字里枚举；另带起始位置提示（hint）与
  回绕，避免每次从头扫。耗时与位图规模只是对数相关。
- **原子分配**：`Allocate(n)` 在同一临界区内完成“查找 + 置位 + 计数”，
  并发分配同一段空闲区不会拿到同一块；`FreeRange` 同样原子。
  `FindRun` 保留为只读查询——它与随后的 `Set` 分两步调用不具备原子性，
  需要分配请直接用 `Allocate`。

验收测试（`internal/bitmap/alloc_test.go`）：

| 需求 | 测试 |
|---|---|
| 查找/分配 ≤ 1ms | `TestAllocateBudgetAtIncidentScale`（40 万块，p99 实测约 40ns） |
| 位图 ≤ 8MB | `TestBitmapFootprint`（实测 40 万块 50KB；6000 万块 7.6MB） |
| 空闲块利用率 ≥ 95% | `TestFreeUtilization`（随机分配/释放后复用率 100%） |
| 并发不重复分配 | `TestConcurrentNoDoubleAllocation`（32 协程 + `-race`） |
| 边界长期运行不退化 | `TestBoundaryLongRunNoDegrade`、`TestLastPartialWord` |
| 语义与朴素实现一致 | `TestFindRunMatchesBaseline`（差分对照） |

`internal/bitmapfault` 的 `NaiveAlloc` 还原“查找与置位分离”的朴素分配器，
`TestNaiveAllocRaceEnablesDuplicate` 用确定性的两步交错复现并发重复分配，
用于说明事故根因而非作为生产路径。

```
make test    # go test ./...
make race    # go test -race ./...
```
