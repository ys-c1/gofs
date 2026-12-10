# gofs

块设备文件系统骨架 + **单实例 → 双实例双写无停服迁移**的完整参考实现与验收工具。

## 1. 原有存储骨架

| 包 | 职责 |
|---|---|
| `internal/model` | 共用类型与错误 |
| `internal/block` | 块设备接口与带校验的内存实现 |
| `internal/inode` | inode 分配、回收与引用计数 |
| `internal/journal` | redo 日志、提交与检查点 |
| `internal/dir` | 目录项与路径解析 |
| `internal/fsck` | 一致性扫描，输出孤儿与不一致 |

## 2. 双实例双写迁移（本次新增）

针对线上事故「切换后约 0.3% 键读到旧值、重启一次才恢复」，新增两个包与一个验收命令：

| 路径 | 职责 |
|---|---|
| `internal/kv` | 版本化持久 KV：带 CRC 帧的 WAL（撕裂尾处理）、全局 `Seq` 版本化 LWW、组提交 fsync、快照检查点轮转、有序指纹 Digest |
| `internal/dual` | 切换代理与双写协议：持久 Outbox（全局序号 + OpID 幂等）、并发幂等扇出与指数退避重试、TCP 二进制 RPC 节点/连接池、反熵对账器、读修复、故障注入、0.3% 事故确定性复现、固定方案对照、长稳 soak |
| `cmd/dualwrite` | `node`（真实节点进程）/ `verify`（六段验收 + 闸门 + JSON 证据）/ `bench`（单实例 vs 双写性能） |

### 关键不变量

1. **全局提交序唯一**：每条写在 Outbox 分配单调 `Seq` 并先落盘；两个实例按 `Seq` 做版本化覆盖，乱序/重复/迟到旧写一律 `Stale` 丢弃 —— 两侧对同一键的最终值只由提交序决定，与到达顺序无关。
2. **写失败率为 0 的实现方式**：客户端写在 Outbox 持久化后并发扇出，对传输错误（含实例 SIGKILL 后的连接拒绝）做幂等退避重试，重试覆盖实例数百毫秒的重启窗口；传输层失败计入 `DeliveryErrors` 但不计客户端失败。
3. **重启不分叉**：节点每条记录先写 CRC-WAL 再进内存表；SIGKILL 后同目录重启重放 WAL（+快照）恢复；后台对账按全量指纹/扫描补齐缺口，对等副本与 Outbox 互为修复源。
4. **0.3% 边界长期不退化**：事故复现器用确定性模型重建朴素无版本双写的顺序翻转+易失缓存遮蔽（精确 0.300%、重启归零）；新栈在更高故障强度（1% 丢包 + 2ms 延迟）的 12 轮 soak 中零错值、零失败，对账积压与 WAL 体积经检查点轮转保持有界。

### 复现与验收

```bash
make test          # 全部单元/竞态/E2E 测试（含真实子进程 SIGKILL E2E）
make race          # go test -race ./...
make verify        # 完整验收（含性能闸门），产物 artifacts/dualwrite-migration/results.json
make bench         # 仅性能基准，产物 artifacts/dualwrite-migration/bench.json
make repro         # 快速验收（quick profile，跳过性能段）
```

也可直接：

```bash
go run ./cmd/dualwrite verify --quick          # 秒级冒烟
go run ./cmd/dualwrite verify                  # 完整六段验收 + 闸门
go run ./cmd/dualwrite bench                   # 单实例 vs 双写 p99/吞吐
```

验收闸门与题面六条要求一一对应：写失败率 0、两实例最终一致、读 p99 ≤ 10ms、
双写吞吐 ≥ 单实例 70%、0.3% 边界长稳不退化、任一实例 SIGKILL 重启后不分叉。
证据与根因分析见 `artifacts/dualwrite-migration/REPORT.md`。

## 3. 测试布局

- `internal/kv/store_test.go`：编解码往返、WAL 半帧、版本序/幂等、**重放 Key 回归**、
  快照轮转、并发、组提交。
- `internal/dual/dual_test.go`：事故率边界、混沌收敛、OpID 幂等、空盘副本修复、
  对照重启、soak、TCP RPC。
- `internal/dual/e2e_test.go`：构建 `cmd/dualwrite` 并运行 `verify --quick --skip-perf`，
  在真实 OS 进程层面验证 SIGKILL/重启与全部非性能闸门（`DUALWRITE_SKIP_E2E=1` 可跳过）。
