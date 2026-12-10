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

## internal/defrag：在线碎片整理（题面 UID reczz28juXWUWyYN）

题面场景：碎片度 0.08 时启动在线整理，整理期间读 p99 从 4ms 升到 150ms；
按“最短段优先、整段搬迁、只复制不回收”的策略搬 1200 段后，碎片度反而
升到 0.12。硬性验收：整理期间 p99 ≤ 12ms、碎片度降到 0.05 以下、搬迁
字节 ≤ 20GB、并发读到的内容一致、整理耗时 ≤ 基线 1.5 倍、内存 ≤ 400MB、
碎片边界长期运行不异常。

### 故障根因与修复

- **碎片度口径**：沿用包内既有定义 `Fragmentation = 占用游程数 / 游程总长度`，
  但先对物理区间做 `CoalesceExtents` 合并——同一打包批次搬到相邻位置的段
  必须按一条游程计数。校准布局（1600 段 / 总长 20000，其中 1200 短段合计
  3333）精确给出初始 `1600/20000 = 0.08`；故障对照 `NaiveRelocatePathology`
  每搬一段追加一个不回收的重复游程，1200 段后 `2800/23333 ≈ 0.120`。
- **正确整理**：`Engine` 按“短段收益优先”把候选段打成约 512 单位的批次，
  在最大空闲游程内分配紧凑目的区（批次大小随最大空隙自适应，碎片极碎时
  自动缩小批次而非空转 `no-space`）；多段有效数据相邻打包，拷贝经
  CRC32 + 回读双重校验后，用 `atomic.Pointer[Snapshot]` 一次原子切换整批
  映射，再 `DrainReaders` 等旧位置读者排空，最后回收源区间并合并相邻空隙。
  校准场景实测一轮把碎片度降到 **0.0414**，仅搬迁 **2.00 GiB**（预算 20GB）。
- **读延迟保护**：搬迁按 1MiB 量子切片，量子边界调用 `Throttle` 退让；
  `Throttle` 用最近读 p99 窗口做 AIMD（超软线 8ms 加倍间隔，低延迟减半）。
  `LatencyModel` 是确定性单设备排队离散事件仿真（Go 端口与校准原型一致）：
  基线 p99 校准到 **4.45ms**，naive 整段大 I/O 对照 **146.9ms**，
  读优先 + 小量子的 smart 策略 **5.89ms（≤12ms）**，耗时比 **1.262（≤1.5）**。
- **并发与一致性**：`Compact` 单飞，并发调用共享同一次运行与报告
  （`TestCompactSingleFlight` 用计数 Mover 证明只搬一轮）；读路径取不可变
  快照后在排空读锁内访问数据面，旧区间在读者排空后才回收；
  `TestConcurrentReadsDuringCompaction` 用真实内存字节面、慢搬运器放大
  重叠窗口、12 读者 ×600 次 CRC 核对 + 静止全量回读，`-race` 下零不一致。
- **边界长期运行**：`Hysteresis` 双阈值（≥0.08 启动、≤0.045 停止，
  (0.045,0.08) 带内跳过）配合 `RunBoundaryLoop` 与确定性 `Churner`
  （随机偏移切碎空闲 + 删除未打包段）。60 周期实测 3 次触发全部收敛、
  57 次带内跳过、峰值碎片度 0.082、RSS 漂移 1.109、goroutine 不泄漏、
  峰值 RSS 12.3MB。
- **内存有界**：字节搬运复用 ≤1MiB 缓冲；规模场景用 `ModelMover` 只走
  记账与状态机，不分配 GB 级数据；`PeakRSSBytes`（Linux rusage）纳入硬门。

### 验收工具与一键脚本

```bash
bash scripts/verify_defrag.sh     # gofmt/vet/全量测试/race/三场景/gate 汇总
make defrag-verify                 # 同上
make defrag-race                   # 仅 defrag 包竞态测试
go run ./cmd/defragcheck naive     # 故障对照复现
go run ./cmd/defragcheck accept    # 修复版 SLO 硬门 + 并发一致性 + 内存
go run ./cmd/defragcheck long      # 碎片边界 60 周期长稳
go run ./cmd/defragcheck gate --summary reports/defrag/SUMMARY.md \
  reports/defrag/naive.json reports/defrag/accept.json reports/defrag/long.json
```

最近一次完整运行的机器实测（go1.26.8 / 16 核）见
`reports/defrag/SUMMARY.md` 与三份 JSON：23 项硬门全部通过。

