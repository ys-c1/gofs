package inode

import (
	"strings"
	"testing"
)

// TestAcceptance_Headline10000NoLeak 逐阶段复现题目事故并验证修复：
// 10000 个文件并发创建后可用 inode 恰好净减 10000（而非 10300），
// 并发删除后泄漏为 0（而非 900），失败率为 0、无重复 inode、审计为空。
func TestAcceptance_Headline10000NoLeak(t *testing.T) {
	r := &AcceptReport{OK: true}
	runHeadline(r, DefaultAcceptOptions())
	t.Logf("\n%s", strings.Join(r.Lines, "\n"))
	if !r.OK {
		t.Fatalf("头条验收未通过：\n%s", r.String())
	}
	if r.CreateAttempts != 10000 || r.CreateFailures != 0 {
		t.Fatalf("创建规模/失败异常：attempts=%d failures=%d", r.CreateAttempts, r.CreateFailures)
	}
	if r.DuplicateInodes != 0 {
		t.Fatalf("出现重复 inode 分配：%d", r.DuplicateInodes)
	}
	if r.ConsumedInodes != 10000 {
		t.Fatalf("可用 inode 净减少 %d，期望 10000（事故基线 10300）", r.ConsumedInodes)
	}
	if r.LeakAfterDelete != 0 || r.UsedAfterDelete != 0 {
		t.Fatalf("删除后泄漏=%d used=%d（事故基线泄漏 900）", r.LeakAfterDelete, r.UsedAfterDelete)
	}
	if rate := r.CreateFailureRate; rate > LimitCreateFailureRate {
		t.Fatalf("创建失败率 %.4f%% 超过 0.1%%", rate*100)
	}
}

// TestAcceptance_SLABudgets 验证并发混合目录操作的分位延迟满足
// 目录操作 p99≤15ms、创建/删除 p99≤5ms。race 构建下只验证负载
// 正确性（阈值断言由 runTiming 内部按 RaceEnabled 跳过）。
func TestAcceptance_SLABudgets(t *testing.T) {
	if testing.Short() {
		t.Skip("延迟 SLA 测试在 -short 下跳过")
	}
	r := &AcceptReport{OK: true}
	o := DefaultAcceptOptions()
	o.TimingPerWorker = 800 // 单测略减样本，仍有 9.6 万样本
	runTiming(r, o)
	t.Logf("\n%s", strings.Join(r.Lines, "\n"))
	if !r.OK {
		t.Fatalf("延迟 SLA 验收未通过：\n%s", r.String())
	}
	if r.Timing == nil || r.Timing.Samples < 1000 {
		t.Fatalf("延迟样本异常：%+v", r.Timing)
	}
	if !RaceEnabled {
		if r.Timing.P99Create > LimitCreateDeleteP99 || r.Timing.P99Delete > LimitCreateDeleteP99 {
			t.Fatalf("创建/删除 p99 超 5ms：create=%s delete=%s", r.Timing.P99Create, r.Timing.P99Delete)
		}
		if r.Timing.P99DirAll > LimitDirOpP99 {
			t.Fatalf("目录操作合并 p99=%s 超 15ms", r.Timing.P99DirAll)
		}
	}
}

// TestAcceptance_RestartMatchesDisk 验证落盘 -> 重新打开 -> 对账：
// 重启后可用计数与只按磁盘目录内容统计的结果完全一致，连续两轮。
func TestAcceptance_RestartMatchesDisk(t *testing.T) {
	r := &AcceptReport{OK: true}
	o := DefaultAcceptOptions()
	o.TempDir = t.TempDir()
	runRestart(r, o)
	t.Logf("\n%s", strings.Join(r.Lines, "\n"))
	if !r.RestartOK || !r.OK {
		t.Fatalf("重启对账验收未通过：\n%s", r.String())
	}
	if r.RestartCycles != 2 {
		t.Fatalf("应完成两轮重启，实得 %d", r.RestartCycles)
	}
	if r.DiskAccount.AvailableByDisk != r.RestartAvailable {
		t.Fatalf("磁盘口径可用 %d 与重启实例 Available %d 不一致",
			r.DiskAccount.AvailableByDisk, r.RestartAvailable)
	}
}

// TestAcceptance_LongRunSoak 验证长期多轮并发建删后泄漏恒为 0、
// 建删计数平衡、周期审计无问题。
func TestAcceptance_LongRunSoak(t *testing.T) {
	r := &AcceptReport{OK: true}
	o := DefaultAcceptOptions()
	o.SoakRounds = 30
	o.SoakPerWorker = 20
	runSoak(r, o)
	t.Logf("\n%s", strings.Join(r.Lines, "\n"))
	if !r.OK {
		t.Fatalf("长期浸泡验收未通过：\n%s", r.String())
	}
	if r.SoakLeak != 0 || !r.SoakBalanced || len(r.SoakAudit) != 0 {
		t.Fatalf("浸泡后异常：leak=%d balanced=%v audit=%v", r.SoakLeak, r.SoakBalanced, r.SoakAudit)
	}
}

// TestAcceptance_FullReport 跑完整 RunAcceptance（与 cmd/gofs demo 同一条
// 代码路径），要求总报告 OK。平台验收脚本可直接运行：
//
//	go test -count=1 -v ./internal/inode -run TestAcceptance_FullReport
func TestAcceptance_FullReport(t *testing.T) {
	if testing.Short() {
		t.Skip("完整验收在 -short 下跳过")
	}
	r := RunAcceptance(DefaultAcceptOptions())
	t.Logf("\n%s", r.String())
	if !r.OK {
		t.Fatalf("完整验收报告存在未通过项")
	}
}
