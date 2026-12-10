package sparse

import (
	"bytes"
	"strings"
	"testing"
)

// TestAcceptanceGates 跑全部验收闸门并逐条断言。
func TestAcceptanceGates(t *testing.T) {
	rep, err := RunAcceptance()
	if err != nil {
		t.Fatalf("验收运行失败：%v", err)
	}
	for _, g := range rep.Gates {
		if !g.Pass {
			t.Errorf("闸门未过：%s\n  判据：%s\n  实测：%s", g.Name, g.Criterion, g.Actual)
		}
	}
	if !rep.Pass {
		t.Fatalf("总体验收未通过：\n%s", FormatReport(rep))
	}
	if len(rep.Gates) != 6 {
		t.Fatalf("闸门数应为 6：%d", len(rep.Gates))
	}
}

// TestRunCLIPasses 验证命令行入口输出报告、退出码为 0（不写 JSON）。
func TestRunCLIPasses(t *testing.T) {
	var out bytes.Buffer
	code := RunCLI(&out, []string{"--out="})
	if code != 0 {
		t.Fatalf("RunCLI 退出码 %d，输出：\n%s", code, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"全部闸门通过 = PASS", "占用与真实一致", "删除后 5 秒内回收",
		"统计耗时不超过 10ms", "读到的一致", "0.95 空洞边界长稳", "并发删除计数正确",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("报告缺少关键段落：%s", want)
		}
	}
	if strings.Contains(text, "[FAIL]") {
		t.Fatalf("报告中存在失败闸门：\n%s", text)
	}
}
