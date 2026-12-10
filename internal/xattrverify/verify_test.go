package xattrverify

import (
	"bytes"
	"os"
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

// TestRunCLIOutput 验证命令行入口输出报告且退出码为 0。
func TestRunCLIOutput(t *testing.T) {
	var out bytes.Buffer
	code := RunCLI(&out, []string{"--json="})
	if code != 0 {
		t.Fatalf("RunCLI 退出码=%d，输出：\n%s", code, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"全部闸门通过 = PASS",
		"超上限明确报错且计数与实际一致",
		"计数与实际始终一致",
		"读写耗时不超过 1ms",
		"并发设置结果一致",
		"属性数边界长期运行不退化",
		"内存不超过 32MB",
	} {
		if !bytes.Contains([]byte(text), []byte(want)) {
			t.Errorf("报告缺少关键段落：%s", want)
		}
	}
	if bytes.Contains([]byte(text), []byte("[FAIL]")) {
		t.Fatalf("报告中存在失败闸门：\n%s", text)
	}
}

// TestRunCLIJSON 验证 --json 报告可写出且包含闸门结果。
func TestRunCLIJSON(t *testing.T) {
	path := t.TempDir() + "/report.json"
	var out bytes.Buffer
	if code := RunCLI(&out, []string{"--json=" + path}); code != 0 {
		t.Fatalf("RunCLI json 退出码=%d：%s", code, out.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 JSON 报告失败：%v", err)
	}
	if !bytes.Contains(raw, []byte(`"pass": true`)) {
		t.Fatalf("JSON 报告缺少 pass:true：%s", raw)
	}
}
