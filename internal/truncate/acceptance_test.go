package truncate

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// TestAcceptance8GBTruncateGates 跑题面规模的完整验收，逐条断言六个硬性闸门。
// 这是平台生成验证脚本时最可能直接运行的入口之一（也可 go run ./cmd/truncverify）。
func TestAcceptance8GBTruncateGates(t *testing.T) {
	rep, err := RunAcceptance(DefaultOptions())
	if err != nil {
		t.Fatalf("验收运行失败：%v", err)
	}
	for _, g := range rep.Gates {
		if !g.Pass {
			t.Errorf("闸门未过：%s\n  判据：%s\n  实测：%s", g.Name, g.Criterion, g.Actual)
		}
	}
	for _, bc := range rep.Boundaries {
		if !bc.Pass {
			t.Errorf("边界用例未过：%s —— %s", bc.Name, bc.Detail)
		}
	}
	if !rep.Pass {
		t.Fatalf("总体验收未通过：\n%s", FormatReport(rep))
	}

	// 关键数字再做一次独立硬断言，避免报告聚合逻辑自欺。
	m := rep.Fixed
	if m.RecoveryRate < GateRecoveryRate {
		t.Fatalf("回收率 %.4f%% 低于 99%%", m.RecoveryRate*100)
	}
	if m.WallMS/1000.0 > GateLatency.Seconds() {
		t.Fatalf("耗时 %.3f ms 超过 2s", m.WallMS)
	}
	if !raceEnabled && int64(m.VmHWMBytes) > GateMemoryBytes {
		t.Fatalf("VmHWM %.1f MiB 超过 200MiB", float64(m.VmHWMBytes)/(1<<20))
	}
	if m.FreedBlocks != m.OldBlocks-m.NewKeepBlocks {
		t.Fatalf("回收块数 %d 与切分应释放 %d 不一致", m.FreedBlocks, m.OldBlocks-m.NewKeepBlocks)
	}
	if m.PoolUsedAfter != m.ExpectedPoolUsed {
		t.Fatalf("池计数 %d != 期望 %d", m.PoolUsedAfter, m.ExpectedPoolUsed)
	}
	if rep.Concurrency.ReaderFailures != 0 || rep.Concurrency.AccountingMismatches != 0 {
		t.Fatalf("并发核对失败：%+v", rep.Concurrency)
	}
	t.Logf("8GB→1MB：回收率 %.4f%%，耗时 %.3f ms，VmHWM %.1f MiB，并发读 %d 次零失败",
		m.RecoveryRate*100, m.WallMS, float64(m.VmHWMBytes)/(1<<20), rep.Concurrency.ReaderChecks)
}

// TestAcceptanceLatencyMargin 多次运行主场景，确认耗时闸门在机器负载下仍有
// 数量级余量（实现是 O(Extent) 元数据操作，不随 8GB 块数线性增长）。
func TestAcceptanceLatencyMargin(t *testing.T) {
	for i := 0; i < 3; i++ {
		env, err := buildScaleEnv(DefaultOptions(), TicketOldBytes, TicketNewBytes)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		res, err := env.file.Truncate(TicketNewBytes)
		wall := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if wall > GateLatency {
			t.Fatalf("第 %d 次截断耗时 %v 超闸门", i+1, wall)
		}
		if res.FreedBlocks != env.oldBlocks-res.KeepBlocks {
			t.Fatalf("第 %d 次回收计数错误", i+1)
		}
		t.Logf("第 %d 次：%v（释放 %d 块 / %d 个 Extent 调用）",
			i+1, wall, res.FreedBlocks, res.DroppedExtents)
	}
}

// TestRunCLIPasses 验证命令行入口输出报告且退出码为 0（不写 JSON 文件）。
func TestRunCLIPasses(t *testing.T) {
	var out bytes.Buffer
	code := RunCLI(&out, []string{"--out="})
	if code != 0 {
		t.Fatalf("RunCLI 退出码 %d，输出尾部：\n%s", code, out.String())
	}
	text := out.String()
	for _, want := range []string{"全部闸门通过 = PASS", "回收率不低于 99%", "截断耗时不超过 2 秒",
		"内存不超过 200MB", "块边界截断不产生读不出来的半文件", "并发截断回收计数正确"} {
		if !strings.Contains(text, want) {
			t.Errorf("报告缺少关键段落：%s", want)
		}
	}
	if strings.Contains(text, "[FAIL]") {
		t.Fatalf("报告中存在失败闸门：\n%s", text)
	}
}
