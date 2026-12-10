#!/usr/bin/env bash
# 本题（UID reczz28juXWUWyYN：碎片度 0.08 启动在线整理，p99 4ms→150ms、
# 搬 1200 段后碎片度反升 0.12）的一键验收。
#
# 流程：gofmt → vet → 全量单元测试 → defrag 竞态测试 → 构建验收程序
#       → naive 故障复现 / accept SLA 硬门 / long 边界长稳
#       → gate 汇总 reports/defrag/SUMMARY.md
#
# 所有阈值都是题面数字（p99≤12ms、碎片度<0.05、搬迁≤20GB、
# 耗时≤基线1.5倍、RSS≤400MB、并发一致、边界长期不异常）。
# 任一硬门失败本脚本以非零退出。
#
# 可调环境变量：
#   DEFRAG_CYCLES=60          long 场景周期数
#   MIN_MEM_AVAILABLE_MB=512  开跑前整机可用内存预检（0 关闭）
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

REPORT_DIR="$ROOT/reports/defrag"
BIN="$ROOT/bin/defragcheck"
mkdir -p "$REPORT_DIR" "$ROOT/bin"

CYCLES="${DEFRAG_CYCLES:-60}"
MIN_MEM_AVAILABLE_MB="${MIN_MEM_AVAILABLE_MB:-512}"

echo "== [0/7] 环境预检 =="
go version
echo "CPUs=$(nproc)  CYCLES=$CYCLES"
if [ "$MIN_MEM_AVAILABLE_MB" != "0" ] && [ -r /proc/meminfo ]; then
  AVAIL_KB="$(awk '/MemAvailable:/ {print $2}' /proc/meminfo)"
  AVAIL_MB=$((AVAIL_KB / 1024))
  echo "MemAvailable=${AVAIL_MB}MB（预检下限 ${MIN_MEM_AVAILABLE_MB}MB）"
  if [ "$AVAIL_MB" -lt "$MIN_MEM_AVAILABLE_MB" ]; then
    echo "整机可用内存不足，为避免与同机任务互相影响，终止验收。" >&2
    echo "可等其他任务结束后重跑，或显式 MIN_MEM_AVAILABLE_MB=0 跳过。" >&2
    exit 3
  fi
fi

echo "== [1/7] gofmt 检查（新增/改动包） =="
UNFMT="$(gofmt -l internal/defrag cmd/defragcheck)"
if [ -n "$UNFMT" ]; then
  echo "以下文件未格式化，请先运行 gofmt -w:"
  echo "$UNFMT"
  exit 1
fi
echo "gofmt OK"

echo "== [2/7] go vet（defrag 包与验收命令） =="
go vet ./internal/defrag/... ./cmd/defragcheck/...
echo "vet OK"

echo "== [3/7] 全量单元测试（仓库全部包） =="
go test -count=1 -timeout 300s ./... 2>&1 | tee "$REPORT_DIR/go-test.log"

echo "== [4/7] defrag 竞态测试 =="
go test -race -count=1 -timeout 420s ./internal/defrag/... 2>&1 | tee "$REPORT_DIR/go-test-race.log"

echo "== [5/7] 构建验收程序 =="
go build -o "$BIN" ./cmd/defragcheck
echo "build OK: $BIN"

# 三个场景分开运行：各自独立进程，RSS 测量互不污染。
# 场景自身的硬门失败不立即中断脚本，交给最后的 gate 统一判定。
set +e
echo "== [6/7] naive 故障复现（0.08→0.12、p99≈150ms） =="
"$BIN" naive --json "$REPORT_DIR/naive.json" 2>&1 | tee "$REPORT_DIR/naive.log"
NAIVE_CODE=${PIPESTATUS[0]}

echo "== [6/7] accept 修复版 SLA 硬门 + 并发一致性 + 内存 =="
"$BIN" accept --json "$REPORT_DIR/accept.json" 2>&1 | tee "$REPORT_DIR/accept.log"
ACCEPT_CODE=${PIPESTATUS[0]}

echo "== [6/7] long 碎片边界长稳（${CYCLES} 周期） =="
"$BIN" long --cycles "$CYCLES" --json "$REPORT_DIR/long.json" 2>&1 | tee "$REPORT_DIR/long.log"
LONG_CODE=${PIPESTATUS[0]}
set -e

echo "naive exit=$NAIVE_CODE  accept exit=$ACCEPT_CODE  long exit=$LONG_CODE"

echo "== [7/7] 汇总与总判定 =="
"$BIN" gate \
  --summary "$REPORT_DIR/SUMMARY.md" \
  "$REPORT_DIR/naive.json" "$REPORT_DIR/accept.json" "$REPORT_DIR/long.json" \
  2>&1 | tee "$REPORT_DIR/gate.log"
GATE_CODE=${PIPESTATUS[0]}

echo
echo "汇总报告: $REPORT_DIR/SUMMARY.md"
if [ "$GATE_CODE" -eq 0 ] && [ "$NAIVE_CODE" -eq 0 ] && [ "$ACCEPT_CODE" -eq 0 ] && [ "$LONG_CODE" -eq 0 ]; then
  echo "================ 验收全部通过 ================"
  exit 0
fi
echo "================ 验收存在未通过项（gate=$GATE_CODE naive=$NAIVE_CODE accept=$ACCEPT_CODE long=$LONG_CODE） ================"
exit 1
