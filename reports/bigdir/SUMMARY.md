# bigdir 验收汇总

题面要求：查找 ≤2ms、最长链 ≤40、内存 ≤128MB；并发创建删除节点号一致；500000 项边界长期运行不退化。

## naive 事故复现与线性诊断（pass=true，耗时 1.6s）

| 门 | 要求 | 实测 | 单位 | 阈值 | 类型 | 结果 |
|---|---|---:|---|---|---|---|
| naive_full_chain_reaches_1000 | 复现题面“最长链 1200”量级的千级冲突链 | 2103 | nodes | full_max_chain >= 1000 | 硬门 | PASS |
| naive_postdelete_chain_still_huge | 删除一半后链长仍是 40 验收线的数十倍 | 1091 | nodes | post_delete_max_chain >= 400 | 硬门 | PASS |
| naive_postdelete_p99_reported | 记录朴素基线删半后的查找 p99（绝对值随运行时变化，仅诊断） | 0.005267 | ms | diagnostic only | 诊断 | PASS |
| chain_scan_linear_fit_r2 | 查找耗时随链长线性上升（题面观测） | 0.9987 | r2 | R^2 >= 0.90 | 硬门 | PASS |
| chain_scan_1200_vs_128_ratio | 1200 链尾查成本应显著高于 128 链（链长比 9.4x） | 7.992 | x | ratio >= 4.0 | 硬门 | PASS |
| tombstone_chain_physically_retained | 说明删除后链不收缩的回归机制：600 墓碑仍在 1200 物理链上被扫描 | 600 | tombstones | marked == 600 | 诊断 | PASS |

## accept 50 万规模 SLO 验收（pass=true，耗时 0.6s）

| 门 | 要求 | 实测 | 单位 | 阈值 | 类型 | 结果 |
|---|---|---:|---|---|---|---|
| full_count_500000 | 单个目录装载到 500000 项边界 | 5e+05 | entries | Len == 500000 | 硬门 | PASS |
| chain_full_under_40 | 满载最长链不超过 40 | 15 | nodes | MaxChain <= 40（结构上限 15） | 硬门 | PASS |
| memory_accounted_under_128mb | 目录结构自身记账内存不超过 128MB | 22.63 | MB | AccountedBytes <= 128 MiB | 硬门 | PASS |
| process_peak_rss_under_128mb | 验收进程峰值 RSS 不超过 128MB（强口径） | 30.27 | MB | rusage Maxrss <= 128 MB | 硬门 | PASS |
| after_delete_half_count | 删除一半后剩 250000 项 | 2.5e+05 | entries | Len == 250000 | 硬门 | PASS |
| chain_after_delete_half_under_40 | 删除一半后最长链不超过 40（事故场景的直接回归门） | 13 | nodes | MaxChain <= 40 | 硬门 | PASS |
| memory_after_delete_under_128mb | 删半后内存随真摘链回落，不被墓碑/垃圾撑住 | 12.06 | MB | AccountedBytes <= 128 MiB | 硬门 | PASS |
| final_full_keyspace_readback | 50 万次回读：存活项节点号全对、已删项全 NotFound | 0 | bad reads | mismatch == 0 且 read_error == 0 且 deleted_visible == 0 | 硬门 | PASS |
| read_p99_under_2ms | 查找 p99 不超过 2ms（事故时 32ms） | 0.93 | us | p99 <= 2000 us | 硬门 | PASS |
| read_p999_under_2ms | 99.9 分位查找同样不超过 2ms，留调度抖动余量 | 3.644 | us | p999 <= 2000 us | 硬门 | PASS |
| read_avg_under_1ms | 平均查找耗时留有数量级余量 | 0.324 | us | avg <= 1000 us | 硬门 | PASS |

## coherence 并发一致性（pass=true，耗时 10.0s）

| 门 | 要求 | 实测 | 单位 | 阈值 | 类型 | 结果 |
|---|---|---:|---|---|---|---|
| concurrent_reads_coherent | 并发创建删除交错时，读到的节点号都属于该名字 Create 登记集合（无串名/错节点） | 0 | bad reads | bad_reads == 0 | 硬门 | PASS |
| concurrent_write_errors_expected_only | 除 ErrExists/ErrNotFound 这类竞争结果外不得有意外错误 | 0 | errors | unexpected_errors == 0 | 硬门 | PASS |
| concurrent_read_p99_under_2ms | 写者持续创建删除时，读者 p99 仍不超过 2ms | 90.16 | us | contended p99 <= 2000 us | 硬门 | PASS |
| steady_phase_exact_node_numbers | 稳定映射下 16 读者并发回读 48000 次节点号全一致 | 0 | bad reads | steady_bad == 0 | 硬门 | PASS |
| coherence_duration_completed | 并发阶段按配置时长跑完（≥90%） | 10 | s | elapsed >= 9s | 硬门 | PASS |

## long 边界长期运行（pass=true，耗时 24.3s）

| 门 | 要求 | 实测 | 单位 | 阈值 | 类型 | 结果 |
|---|---|---:|---|---|---|---|
| long_window_read_p99_under_2ms | 每个 churn 窗口的查找 p99 都不超过 2ms，长期不退化 | 9.387 | us | max window p99 <= 2000 us | 硬门 | PASS |
| long_max_chain_under_40 | 长期 churn 全程最长链不超过 40 | 15 | nodes | MaxChain <= 40 | 硬门 | PASS |
| long_count_preserved_at_boundary | 每轮同名删建后目录项数始终等于 500000 | 0 | rounds | count_violations == 0 | 硬门 | PASS |
| long_accounted_no_drift | 结构内存无长期漂移（分裂/合并与节点回收平衡） | 1 | ratio | last_third_median / first_third_median <= 1.15 | 硬门 | PASS |
| long_peak_rss_under_128mb | 长期运行进程峰值 RSS 不超过 128MB | 66.52 | MB | rusage Maxrss <= 128 MB | 硬门 | PASS |
| long_final_readback_matches_latest | 长期 churn 后 50 万名字全部读到各自最近节点号 | 0 | mismatches | mismatch == 0 | 硬门 | PASS |
| long_duration_completed | 长期场景跑满配置时长的 90% | 24.28 | s | elapsed >= 22s | 硬门 | PASS |

## 总判定

全部已运行场景的硬门通过。
