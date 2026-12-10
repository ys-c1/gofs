# rename 验收汇总（RID reczz28juXWUZVjY）

题面：改到已存在的目标上，不覆盖也返回成功，原文件被静默丢弃 1200 个；跨目录改名耗时 300ms，成功返回但目录项数少 1。最终要求：不覆盖时明确失败、丢弃为 0、耗时不超过 20ms、目录项数一致；并发改名时节点号一致，目标存在这一边界上长期运行不退化。

- 目标模块：`internal/rename`（原地修复，未新建并行包；既有 `rename_test.go` 一行未改且保持通过）
- 验证入口：`go test -count=1 ./internal/rename/...`、`go test -race -count=1 ./internal/rename/...`、`go run ./cmd/renamecheck`
- 机器可读结果：`reports/rename/accept.json`（`cmd/renamecheck` 当次运行写出，10 个硬门全部 PASS，总耗时约 0.9s；下列数字取自 2026-12-11 04:39 (+08:00) 那次运行，复跑会有小幅抖动）
- 环境：Linux 6.18 WSL2，Go `go1.26.8 linux/amd64`，16 CPU

## 根因诊断

修复前 `Tree.Rename` 的目录判定 `isDir` 对 `entries` 做**全表前缀扫描**，每次改名 O(条目数)；且 Tree 无任何并发保护，`Rename` 的“检查—删除—写入”不是原子的。题面三个症状分别对应：

1. **静默丢弃 1200 个**：去掉/绕过覆盖判断时，`entries[to] = ino` 直接覆盖已存在目标的节点号，原目标条目被孤儿化；循环 1200 次即丢 1200 个。
2. **跨目录改名 300ms**：大目录下每次 `isDir` 全表扫描。用修复前算法的独立 oracle 实测（`cmd/renamecheck` 的 `diagnosis`）：

| 树条目数 | 旧扫描单次中位 | 索引版单次中位 | 中位加速比 |
|---:|---:|---:|---:|
| 10,000 | 60.0 µs | 0.33 µs | 181× |
| 40,000 | 264.6 µs | 0.87 µs | 304× |
| 100,000 | 550.7 µs | 0.86 µs | 641× |

   500,000 条目下连续 100 次跨目录改名的整批对照：**旧扫描 414.3ms（单次约 4.14ms 扫描，批次量级与题面 300ms 一致）**，索引版整批 **0.160ms（约 1.6µs/次）**，加速约 **2596×**（极小计时项在不同运行间有抖动，首次运行测得 419.2ms vs 0.075ms、5584×）。

3. **目录项数少 1 / 并发节点号不一致**：扁平 map 的删除与写入之间若有分支遗漏或并发交错，计数与映射就会漂移；无锁并发还会触发 Go map 并发读写 panic。

## 修复要点（`internal/rename/rename.go`）

- 新增 `childCount[dir]`（直接子条目数）与 `descCount[dir]`（任意深度后代数）两组索引，插入/删除/移动时沿路径祖先 O(深度) 平移；`isDir` 由 O(n) 全表扫描降为 O(1) 查表，跨目录改名整体为 O(路径段数)。
- 同一把 `sync.RWMutex` 保护全部状态；`Rename` 在**同一把写锁内**完成校验与提交，目标存在边界上“判定失败零副作用”或“恰好一个改名者提交”。
- 不覆盖且目标存在时，在任何写操作之前返回仓库既有哨兵 `model.ErrInUse`（与原测试的 `==` 断言兼容；另导出别名 `ErrTargetExists`），拒绝路径不触碰任何 map/索引。
- 覆盖语义明确：`overwrite=true` 且目标存在时替换目标映射、源路径消失（rename(2) 语义，两名合一总条目按语义减一）；目标不存在时“摘源 + 插目标”，`Len()` 与各目录计数平移一致。
- 新增只读对账 API：`Len()`、`DirEntryCount(dir)`、`DescendantCount(dir)`、`Snapshot()`。

## 题面要求 → 闸门/实测对照（数字取自 `accept.json` 当次运行）

| 题面要求 | 验收闸门 | 实测 | 阈值 | 结果 |
|---|---|---:|---|---|
| 不覆盖时明确失败 | `no_overwrite_explicit_failure_1200` | 1200/1200 返回 `ErrInUse`（两种碰撞形态各 1200） | 1200/1200 | PASS |
| 丢弃为 0 | `zero_silent_drops_1200` | 成对形态 lost=0 changed=0；共用目标形态 lost=0 changed=0，目标 ino 保持 999 | lost=0 changed=0 | PASS |
| 跨目录改名 ≤20ms | `cross_dir_rename_latency_under_20ms` | 100,033 条目树、300 次采样：median 0.00032ms、p99 0.00062ms、max 0.0041ms | median/p99 ≤ 20ms | PASS（余量 >3 万倍） |
| 目录项数一致 | `cross_dir_entry_count_consistent` | 每次改名后 `Len` 恒为 100033；`/work/src` 99700、`/work/dst` 300；计数违约 0、回读错误 0 | 全部一致 | PASS |
| 并发改名节点号一致（已存在目标） | `concurrent_existing_target_all_reject` | 8 轮×16 goroutine=128 次并发撞同一已存在目标：128 次全部 `ErrInUse`，所有目标/源节点号回读不变 | 全部拒绝且一致 | PASS |
| 并发竞争同一新目标 | `concurrent_fresh_target_single_winner` | 64 源竞争同一新目标：赢家 1、`ErrInUse` 63、其他 0；目标 ino 当次为 163（∈源集合 {100..163}，赢家随调度而定）；恰 1 个源消失；`Len=65` | 原子单赢家 | PASS |
| 并发覆盖风暴 | `concurrent_overwrite_storm_inode_valid` | 64 并发覆盖：失败 0；存活目标 ino 当次 137（∈{100..163}，最后写入者）；残留源 0；`Len=2` | 节点号合法、计数收敛 | PASS |
| 目标存在边界长期不退化 | `long_run_reject_boundary_no_degradation` | 20,000 次边界拒绝：坏结果 0、`Len=3`；首段中位 45ns、末段 44ns、p99 0.000047ms、max 0.022ms | 全失败、p99≤20ms、无数量级退化 | PASS |
| 并发长稳 | `long_run_concurrent_boundary_soak` | 16 goroutine×2000=32,000 次：失败 0、`Len=3`，wall 1.30ms（约 41ns/次） | fails=0、计数不变 | PASS |
| 反复覆盖计数不漂移 | `long_run_pingpong_count_drift` | 5000 轮 a↔b 覆盖改名：节点号恒为 42，`DirEntryCount(/pp)=1`、`Len=2` 全程 | violations=0 | PASS |
| 旧算法事故复现 | `diagnosis`（诊断门） | 50 万条目×100 次：旧扫描 414.3ms vs 索引版 0.160ms（首次运行 419.2ms vs 0.075ms） | 根因可复现、修复有效 | PASS（诊断） |

## 测试与证据

- `internal/rename/rename_test.go`：题面原有测试，**原样保留**，断言 `ErrInUse`、覆盖后节点号、源消失、源不存在报错——全部通过。
- `internal/rename/acceptance_test.go`：上述 1200 零丢弃、十万树延迟/计数、三种并发形态（含并发读者）、20000 次长稳、32000 次并发 soak、5000 轮 ping-pong、目录保护与记账不变量。
- `internal/rename/diagnose_test.go`：旧 O(n) oracle 与索引版的同负载缩放对照（`TestDiagnoseNaiveScanCost`）。
- `internal/rename/bench_test.go`：`BenchmarkRenameRejectExists`、`BenchmarkRenamePingPong`、`BenchmarkRenameCrossDirLargeTree`、`BenchmarkLookup`（`go test -bench=. ./internal/rename` 可复跑）。
- `cmd/renamecheck`：独立验收命令，输出本目录 `accept.json`，硬门失败时退出码 1。

复跑：

```bash
go test -count=1 ./internal/rename/...
go test -race -count=1 ./internal/rename/...
go test -count=1 ./...
go run ./cmd/renamecheck -out reports/rename/accept.json
```
