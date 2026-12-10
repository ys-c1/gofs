# gofs

块设备文件系统骨架：块设备与校验、inode 表、redo 日志、目录解析、一致性检查。

| 包 | 职责 |
|---|---|
| `internal/model` | 共用类型与错误 |
| `internal/block` | 块设备接口与带校验的内存实现；`file.go` 提供文件支撑块设备（真实落盘/重启重开） |
| `internal/inode` | inode 分配、回收与引用计数；并发安全表、状态编解码、端到端并发文件模型 `FS` 与验收 harness |
| `internal/journal` | redo 日志、提交与检查点 |
| `internal/dir` | 并发安全的目录项与路径解析（`Link/Create/Unlink/Lookup/Snapshot`） |
| `internal/fsck` | 一致性扫描，输出孤儿与不一致 |

## inode 并发泄漏修复（本任务）

**事故形态**：并发创建 10000 个文件后可用 inode 净减少 10300（多占 300），
删除后只回收 9400，泄漏 900。根因是旧 `inode.Table` 无锁：
“扫描空闲槽 → 置 InUse → `used++`”在临界区之外，并发下多个分配者拿到同一
槽位、`used` 计数丢失更新；删除/回收与分配竞争又使部分 inode 的状态无法回退。
`internal/inode/baseline_test.go` 用刻意保留的无锁对照实现复现了同一缺陷
（200 个并发分配产生 193 次重复槽位、裸计数漂移 177），该对照文件仅在
非 `-race` 构建下编译。

**修复要点**：

1. `Table` 全部状态由同一把互斥锁保护；空闲编号用 O(1) 栈管理，
   `Alloc` 的“找空闲+置位+计数”与 `Drop` 的“减引用+归零回收+计数回退”
   都是原子临界区，并发分配绝不重复，`used == InUse 数 == Total-len(free)`。
2. `Audit()` 在静止点核对计数、InUse 槽位、空闲栈三者（含重复入栈、
   空闲槽不在栈中等泄漏形态），返回问题列表。
3. `EncodeState/DecodeState` 用带 CRC32 的定长帧持久化 inode 表；
   `FS.Save/OpenFS` 把 inode 表 + 目录名 + 文件内容快照写入
   `block.Device`（块 0 头 + 4KiB payload 分块 + CRC），重启后全部状态
   从磁盘字节重建；`RecountDisk` 只按磁盘目录项独立统计不同 inode 数，
   与重启实例的 `AvailableInodes()` 对账。
4. `FS.CreateData/Delete` 在同一把 FS 写锁内完成
   “分配 inode → 暂存内容 → 目录独占建名”与“摘名 → 删内容 → 释放 inode”。
   同名竞争失败或建名失败时立即 `Drop` 回滚并删除暂存内容，失败尝试
   零残留——这是“并发建删泄漏为 0”的结构保证。
5. 目录表 `dir.Table` 同样改为 RWMutex 保护并新增独占 `Create`/`Unlink`，
   目录操作热路径只有 map 查找与计数，无 O(n) 扫描。

**验收命令**（全部无外部依赖，仅用标准库）：

```bash
make test                 # go test ./...
make race                 # go test -race ./...（全仓 race 干净）
go run ./cmd/gofs demo    # 运行完整验收并打印指标，任一硬指标不达标退出码 1
go test -count=1 -v ./internal/inode -run 'TestAcceptance'
go test -count=1 -race ./internal/inode ./internal/dir ./internal/block
go test -bench=. -benchtime=1s ./internal/inode
```

`cmd/gofs demo` 与 `internal/inode/accept.go` 的 `RunAcceptance` 是同一条
代码路径，覆盖题目全部验收线（本机 i7-13620H、16 核、与其他作业并行时实测）：

| 验收项 | 要求 | 实测 |
|---|---|---|
| 10000 并发创建后可用 inode 净减少 | 恰好 10000 | 10000（旧实现基线 10300） |
| 并发删除后泄漏 | 0 | 0，10000/10000 全部回收（旧基线泄漏 900） |
| 创建失败率 | ≤ 0.1% | 0（10000 次尝试 0 失败） |
| 目录操作 p99（建/删/查合并，14.4 万样本） | ≤ 15ms | ≈ 2.6µs |
| 创建 p99 / 删除 p99（各 4.8 万样本） | ≤ 5ms | 创建 ≈ 0.75ms、删除 ≈ 1.8µs |
| 重启后可用计数 vs 磁盘目录内容 | 一致 | 两轮重启均一致，审计 0 问题 |
| 长期运行（60 轮、约 5 万次建删） | 泄漏不异常增长 | 每轮静止点泄漏 0、建删计数平衡、批次耗时无退化 |

延迟断言只在非 race 构建执行（`raceflag.go`/`raceflag_race.go` 按
`-race` 构建标签切换 `RaceEnabled`）；race 构建下并发正确性压力测试
照常运行。所有计时测试用 p99 而非 max 作为判据并保留数量级余量，
在共享加载机器上不产生偶发失败。

## 分层（原有骨架）

- `internal/block`：物理块设备 `Device` 接口与带每块 CRC32 校验的内存实现 `Mem`；
  `File` 是文件支撑块设备。
- `internal/inode`：inode 分配、回收与引用计数（本任务已并发加固）。
- `internal/journal`：redo 日志、提交与检查点。
- `internal/dir`：目录项与路径解析（本任务已并发加固）。
- `internal/fsck`：一致性扫描，输出孤儿与不一致。
