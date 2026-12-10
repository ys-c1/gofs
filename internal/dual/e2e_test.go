package dual

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// e2eResult 只解析验收结果中测试关心的闸门字段。
type e2eResult struct {
	OverallPass bool `json:"overallPass"`
	Gates       []struct {
		Name    string `json:"name"`
		Pass    bool   `json:"pass"`
		Skipped bool   `json:"skipped"`
	} `json:"gates"`
}

// TestVerifySubprocessE2E 构建 cmd/dualwrite 并运行 quick 验收
// （--skip-perf：性能闸门由完整 verify/bench 与 REPORT 提供证据），
// 其中包含：事故复现、固定方案对照（含 Store 重启）、三个真实节点进程、
// old→A/B 回填、双写窗口中对 A/B 各一次 SIGKILL+同目录重启、
// 长稳 soak（含检查点与重启）。任何闸门失败或进程异常都让测试失败。
//
// 设置 DUALWRITE_SKIP_E2E=1 可跳过（例如仅做快速单测时）。
func TestVerifySubprocessE2E(t *testing.T) {
	if os.Getenv("DUALWRITE_SKIP_E2E") == "1" {
		t.Skip("DUALWRITE_SKIP_E2E=1")
	}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "dualwrite")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dualwrite")
	build.Dir = root
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dualwrite: %v\n%s", err, out)
	}

	resultsPath := filepath.Join(tmp, "results.json")
	workdir := filepath.Join(tmp, "run")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "verify", "--quick", "--skip-perf",
		"--workdir", workdir, "--json", resultsPath)
	// 让 verify 与其派生的 node 子进程处于独立进程组，测试结束时整组清理，
	// 避免超时/失败路径遗留节点进程。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var logBuf strings.Builder
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start verify: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})
	runErr := cmd.Wait()
	if runErr != nil {
		t.Fatalf("verify exited %v\noutput tail:\n%s", runErr, tailLines(logBuf.String(), 60))
	}

	raw, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatalf("read results.json: %v\noutput:\n%s", err, tailLines(logBuf.String(), 60))
	}
	var res e2eResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("parse results: %v", err)
	}
	var failed []string
	for _, g := range res.Gates {
		if g.Skipped {
			continue
		}
		if !g.Pass {
			failed = append(failed, g.Name)
		}
	}
	if !res.OverallPass || len(failed) > 0 {
		t.Fatalf("verify gates failed: %v (overallPass=%v)\noutput tail:\n%s",
			failed, res.OverallPass, tailLines(logBuf.String(), 80))
	}

	// 显式核对六条需求中可在 quick/skip-perf 下验证的闸门都在。
	names := map[string]bool{}
	for _, g := range res.Gates {
		names[g.Name] = true
	}
	for _, want := range []string{
		"事故边界复现",
		"同日程对照零分歧",
		"迁移回填一致",
		"切换全程写失败率为 0",
		"两实例最终值一致",
		"强杀重启不分叉",
		"读 p99 ≤ 10ms",
		"0.3% 边界长期不退化",
	} {
		if !names[want] {
			t.Errorf("missing gate in results: %s", want)
		}
	}
}

func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}
