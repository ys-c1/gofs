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
| `internal/dirfault` | 故障注入：同名多 inode 重复项与丢失项统计 |

## 并发同名创建与目录操作延迟（`internal/dir`）

事故形态：两个进程同时创建同名文件，旧 `Table` 是一张无锁扁平 map，
`Link` 直接赋值、“检查同名 + 插入”不具备原子性，并发下一个名字会留下
多个指向不同 inode 的目录项（压测中出现 120 个名字指向不同 inode），
按名字读到的内容在各创建者之间互相覆盖；所有目录操作共用一张大表，
竞争与重复扫描使目录操作 p99 从 4ms 涨到 180ms。

改法（`internal/dir/dir.go`）：

- **按父目录拆分锁**：目录树的每个目录节点自带一把 `sync.RWMutex`，
  目录项是节点内 `name -> *dentry` 映射。不同目录的操作完全并行；
  同一目录内的建/删串行。路径解析沿树 hand-over-hand 加读锁，锁序
  始终祖先到后代，不会死锁。
- **原子独占创建**：新增 `Create(path, inode)`，在父目录同一临界区内
  完成“同名检查 + 插入”，同名已存在返回 `model.ErrExist` 且不做任何
  修改。120 路并发同名创建恰好 1 个赢家，名字与 inode 一对一，数据层
  同名冲突（`dirfault.Conflicts` 口径）恒为 0。旧 `Link` 的覆盖语义与
  `New/Lookup/Parent/Len` 签名、`dir_test.go` 行为全部保留。
- **删除与对账**：新增 `Unlink`，叶子名字删除后原子计数同步扣减；
  非空目录返回 `model.ErrInUse`。`Len()`（含根的原子计数）与
  `CountTree()`（遍历真实树）、`Audit()`（静止点核对）可互相验证，
  并发建删交错时满足“目录项数 = 基线 + 成功创建数 - 成功删除数”。
- **内容配对**：`internal/dir/files.go` 的 `Files` 在目录表之上绑定
  inode→内容：`CreateFile` 先暂存内容再独占建名，输家的暂存内容立即
  回收，`ReadFile` 经名字解析 inode 取配对内容，端到端保证“同名创建后
  名字与内容一致”。
- **热路径无扫描**：查找/建删都是 O(路径段数 + map O(1))，没有
  O(目录项数) 的遍历；`Entries`/`Snapshot` 仅在列举/审计时复制排序。

验收测试（`internal/dir/dir_concurrent_test.go`，均通过 `-race`）：

| 题目要求 | 测试 | 实测（本机） |
|---|---|---|
| 120 路同名创建后名字/内容一致、冲突 0 | `TestIncident120SameNameDistinctInodes`（3 轮 ×120 协程 + 32 读者） | 每轮 1 赢家、119 个 `ErrExist`，`dirfault.Conflicts` 为空 |
| 复现事故根因并对照修复 | `TestNaiveTwoStepCreateReproducesDuplicate` | 朴素两步交错检出 1 个冲突名；`Table.Create` 对照冲突 0 |
| 名字与内容端到端一致 | `TestFilesFacadeNameContentAtomic` | 赢家内容读回完全一致，删除后 `ErrNotFound` |
| 删建交错目录项与成功操作对账 | `TestCreateDeleteInterleaveAccounting` | 4000 生产/消费精确对账；32 协程混沌负载恒等式成立 |
| p99 ≤ 20ms | `TestSLA_MixedOpsP99Under20ms`（38.4k 样本） | p99≈1.3ms |
| 单热目录竞争 p99 ≤ 20ms | `TestSLA_HotDirectoryContentionP99Under20ms`（64 协程、128k 样本） | p99≈6µs，max≈13ms |
| 长期运行数量不异常、延迟不退化 | `TestLongRunSoakNoGrowthNoDegrade`（120 轮、约 8 万次操作） | 收尾计数回到基线，堆增长 13KB，协程数不变，批次中位无退化 |
| 既有语义不回归 | `dir_test.go` `TestLinkLookup`、`TestCreateUnlinkSemantics`、`TestSnapshotAndTreeView` | 全部通过 |

基准（`internal/dir/dir_bench_test.go`）：`BenchmarkLookupHit` ≈152ns/op、
`BenchmarkCreateUnlinkPair` ≈390ns/op、
`BenchmarkHotDirectoryContendedCreate` ≈489ns/op（16 核并行）。

```
make test    # go test ./...
make race    # go test -race ./...
go test ./internal/dir/ -count=1 -v
go test ./internal/dir/ -bench=. -benchmem -benchtime=200000x
```
