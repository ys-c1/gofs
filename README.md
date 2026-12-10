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

## 预留空间与紧急写入（`internal/reserve`）

事故场景：磁盘只剩 5% 时普通写入仍继续，把预留空间吃光，随后 300 次紧急
任务写入全部失败；监控显示可用 12GB，与实际不符。

修复后的两级空间模型（全部方法并发安全，准入与记账在同一临界区）：

- `Pool`：`New(total, reserve)` 建池；`Take(n, critical)` 中普通写入
  （`critical=false`）只能用 `total-used-reserve`，任何并发时序下都不可能
  动用预留；紧急写入可用 `total-used`。`Replace(oldN,newN,...)` 支持同键
  覆写按净增量准入；`Snapshot()` 提供原子一致读数。
- `Manager`：预留感知的写入路径，`Write/Read/Delete` 绑定空间准入与键值
  存储；`Read` 返回副本保证写入后读回一致；`Snapshot()` 同时给出记账用量
  与内容字节和（二者恒等，`Verify()` 可校验漂移）。
- `Stats` / `Monitor`：原子计数、固定桶延迟分位（含 8ms 越界计数）与
  实时监控读数；监控每次都取一致快照，不存在陈旧 gauge，观测偏差恒为 0。

验收门禁（`make reserve-check`，即 `go run ./cmd/reservecheck`，报告写入
`artifacts/reserve-acceptance.json`）：

1. 错误实现对照复现：naive 普通写入吃光 12GB 预留、监控仍报 12GB、紧急失败 300/300；
2. 普通写入不得动用预留：5% 边界普通准入 0 字节；并发 1 字节申请精确等于
   `total-reserve`（180000/180000），预留内紧急申请 20000/20000；
3. 紧急写入失败为 0：GB 级重放 300/300、1% 边界 300/300；
4. 统计偏差 ≤ 1%：所有采样点偏差为 0；
5. 写入后读到的一致：100000 笔并发写入即时读回与全量复算 mismatch=0；
6. 并发观测与实际一致：数千次采样的 `Used==StoredBytes` 恒等式矛盾为 0；
7. 写入延迟 ≤ 8ms：100k 笔端到端 p99 ≈ 0.6ms、普通构建 max ≈ 2–4ms
   （`-race` 全量压测 max ≈ 5–6ms），超 8ms 样本始终为 0；
8. 只剩 1% 边界长期运行不退化：50000 轮写-读-删后记账/键数精确回归，
   首批与末批 p50 无数量级退化，末批 p99 ≈ 4µs。

专项测试：`make reserve-test`（`-race -count=1`）；全仓回归：`make test`、
`make race`。
