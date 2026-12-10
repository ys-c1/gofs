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
| `internal/audit` | 审计日志：连续序号、并发安全、分段 CRC 帧、gzip 轮转、崩溃恢复与回溯核对 |

## 审计日志（internal/audit）

针对“序号 14 处断点、240 次操作回溯缺失、日志到 6GB 后写入 0.1ms→9ms、
占用失控”的问题，`internal/audit` 提供两层 API：

- `Log` 零值可用（`&Log{}` / `New()`），保留骨架语义：`Append(Op)` 由调用方
  显式给序号、严格递增、跳跃允许并由 `Gaps()` 计断点；`Count(inode)` 为 O(1)。
- `Record(inode, kind)` 是生产写入路径：序号在同一把锁内分配并追加，
  并发写入下 `Check()` 的断点数与缺失数恒为 0；`BySeq`/`Trace`/`Missing`
  支持按序号与 inode 回溯。
- `Open(dir, opts...)` 启用文件后端：带 CRC32 的定长帧单次追加（O(1)，
  与日志总大小无关），活跃段按 `WithSegmentBytes` 轮转，封存段后台
  gzip 压缩，打开时重放并截断撕裂尾帧，`audit.meta.json` 保存序号水位，
  `WithMaxBytes`（默认 2GiB）从最老封存段回收以约束物理占用。

验收命令（六项硬指标：断点 0、回溯缺失 0、写入 p99≤1ms、占用≤2GB、
并发计数与内容一致、长期运行不退化）：

```bash
make audit-test      # 全部单元/并发/持久化/恢复/容量/延迟测试
make audit-race      # 同上，-race 检测数据竞争
make audit-bench     # 写入基准（内存/文件/并发）
make audit-verify    # race 测试 + cmd/auditcheck 六闸门实测，写 artifacts/audit-acceptance.json
```

`cmd/auditcheck` 是仓库内可复现的验收工具，默认跑 20 万条 16 并发写入、
两次重开全量回溯、2 万条增长后延迟探测并逐项输出实测数字；
`make audit-soak` 另跑约 6GB 原始帧的规模压测验证压缩与 2GB 占用上限。
