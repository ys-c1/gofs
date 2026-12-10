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
| `internal/rename` | 原子改名、覆盖判定、目录项计数索引与并发安全 |

## 改名（rename）验收

`internal/rename` 用路径→节点号的扁平命名空间建模目录树，并以 `childCount`/`descCount`
索引把目录判定从 O(条目数) 全表扫描降为 O(1)；`Rename` 的校验与提交在同一把写锁内
完成。目标已存在且 `overwrite=false` 时返回 `model.ErrInUse` 且零副作用。

```bash
go test -count=1 ./internal/rename/...     # 1200 次零丢弃、20ms 延迟、计数一致、并发、长稳
go test -race -count=1 ./internal/rename/... # 并发与竞争路径 race 干净
go run ./cmd/renamecheck                    # 结构化闸门报告 -> reports/rename/accept.json
```

题面要求与实测对照见 `reports/rename/SUMMARY.md`。

## 常用命令

```bash
make test        # go test ./...
make race        # go test -race ./...
make rename-check
make vet
```
