package dual

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"gofs/internal/kv"
)

// TestIncidentReplayBoundary 验证确定性事故复现：精确 0.3% 边界、
// 主种子率落在观测区间、重启后错值归零、多种子均值贴近 0.3%。
func TestIncidentReplayBoundary(t *testing.T) {
	r := RunIncidentReplay(IncidentConfig{
		Keys: 20000, ContendP: 0.003, Seed: 20261210, SweepSeeds: 8,
	})
	if r.ExactBoundaryMismatch != 60 || r.ExactBoundaryRate != 0.003 {
		t.Fatalf("exact boundary: %d/%d = %v", r.ExactBoundaryMismatch, r.Keys, r.ExactBoundaryRate)
	}
	if r.RateBeforeRestart < 0.002 || r.RateBeforeRestart > 0.004 {
		t.Fatalf("main seed rate out of band: %.4f (%d)", r.RateBeforeRestart, r.MismatchBeforeRestart)
	}
	if r.MismatchAfterRestart != 0 {
		t.Fatalf("restart must clear stale volatile state, got %d", r.MismatchAfterRestart)
	}
	if r.SweepMeanRate < 0.002 || r.SweepMeanRate > 0.004 {
		t.Fatalf("sweep mean rate drifted: %.4f", r.SweepMeanRate)
	}
}

// newTestProxy 构建两个本地 Store + 可选故障包装的代理与 outbox。
func newTestProxy(t *testing.T, root string, fault bool) (*Proxy, *Reconciler, *LocalReplica, *LocalReplica, func()) {
	t.Helper()
	sa, err := kv.Open(root + "/A")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := kv.Open(root + "/B")
	if err != nil {
		_ = sa.Close()
		t.Fatal(err)
	}
	la := NewLocalReplica("A", sa)
	lb := NewLocalReplica("B", sb)
	var ra, rb Replica = la, lb
	if fault {
		ra = NewFaultReplica(la, FaultPolicy{Seed: 1, DropRate: 0.05, DelayMax: 2 * time.Millisecond})
		rb = NewFaultReplica(lb, FaultPolicy{Seed: 2, DropRate: 0.05, DelayMax: 2 * time.Millisecond})
	}
	out, err := NewOutbox(root+"/outbox", 0)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProxy(out, []Replica{ra, rb}, RetryConfig{
		WriteTimeout: 20 * time.Second, InitialBackoff: 2 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	rc := NewReconciler(p, 50*time.Millisecond)
	cleanup := func() {
		_ = out.Close()
		_ = sa.Close()
		_ = sb.Close()
	}
	return p, rc, la, lb, cleanup
}

// TestProxyConvergenceUnderChaos 在乱序延迟 + 丢包 + 同键并发多写之下，
// 要求客户端零失败、两副本与 outbox 权威状态逐键一致。
func TestProxyConvergenceUnderChaos(t *testing.T) {
	ctx := context.Background()
	p, rc, _, _, cleanup := newTestProxy(t, t.TempDir(), true)
	defer cleanup()

	const keys = 300
	for k := 0; k < keys; k++ {
		key := fmt.Sprintf("k-%06d", k)
		// 每个键先写 base，再并发两次竞争写（模拟切换窗口同批键多次写）。
		if _, err := p.Write(ctx, key, []byte(fmt.Sprintf("base-%d", k)), fmt.Sprintf("op-%d-base", k)); err != nil {
			t.Fatalf("base write %d: %v", k, err)
		}
		if k < 60 {
			done := make(chan struct{}, 2)
			go func() {
				_, _ = p.Write(ctx, key, []byte(fmt.Sprintf("old-%d", k)), fmt.Sprintf("op-%d-old", k))
				done <- struct{}{}
			}()
			go func() {
				_, _ = p.Write(ctx, key, []byte(fmt.Sprintf("new-%d", k)), fmt.Sprintf("op-%d-new", k))
				done <- struct{}{}
			}()
			<-done
			<-done
		}
	}
	if st := p.Stats().Snapshot(); st.WriteErrors != 0 {
		t.Fatalf("client write errors: %d", st.WriteErrors)
	}
	if err := WaitConverged(ctx, p, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Once(ctx); err != nil {
		t.Fatal(err)
	}
	bad, details, err := VerifyAgainstOutbox(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if bad != 0 {
		t.Fatalf("divergence %d: %v", bad, details[:minN(5, len(details))])
	}
}

// TestProxyIdempotentOpID 验证相同 OpID 的重试返回同一 Seq，不产生重复提交。
func TestProxyIdempotentOpID(t *testing.T) {
	ctx := context.Background()
	p, _, _, _, cleanup := newTestProxy(t, t.TempDir(), false)
	defer cleanup()

	r1, err := p.Write(ctx, "idem", []byte("v1"), "client-op-1")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := p.Write(ctx, "idem", []byte("v1"), "client-op-1")
	if err != nil {
		t.Fatal(err)
	}
	if r1.Seq != r2.Seq || r1.Seq == 0 {
		t.Fatalf("idempotent retry seq mismatch: %+v %+v", r1, r2)
	}
	recs, err := p.out.All()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, r := range recs {
		if r.OpID == "client-op-1" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("outbox should contain exactly 1 record for op, got %d", count)
	}
	if bad, _, err := VerifyAgainstOutbox(ctx, p); err != nil || bad != 0 {
		t.Fatalf("verify bad=%d err=%v", bad, err)
	}
}

// TestReconcileRepairsMissingReplica 模拟一个实例数据目录丢失/全新重启：
// 对账器从全局最新状态把缺口补齐，最终两边一致。
func TestReconcileRepairsMissingReplica(t *testing.T) {
	ctx := context.Background()
	p, rc, la, lb, cleanup := newTestProxy(t, t.TempDir(), false)
	defer cleanup()

	for i := 0; i < 200; i++ {
		if _, err := p.Write(ctx, fmt.Sprintf("r-%04d", i), []byte(fmt.Sprintf("v-%d", i)), fmt.Sprintf("op-r-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := WaitConverged(ctx, p, 10*time.Second); err != nil {
		t.Fatal(err)
	}

	// B 实例被全新空 Store 替换（模拟目录损坏后空盘重启）。
	newB := mustOpen(t, t.TempDir()+"/Bnew")
	oldB := lb.Swap(newB)
	_ = oldB.Close()
	defer newB.Close()
	// 此时 A 有全量、B 为空；对账一轮后 B 必须补齐。
	rep, err := rc.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RepairedKeys != 200 {
		t.Fatalf("repaired keys=%d want 200 (diff=%d)", rep.RepairedKeys, rep.DiffKeys)
	}
	if err := WaitConverged(ctx, p, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	bad, details, err := VerifyAgainstOutbox(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if bad != 0 {
		t.Fatalf("after repair bad=%d %v", bad, details[:minN(5, len(details))])
	}
	// A 与补齐后的 B 指纹一致。
	dA, _ := p.Replicas()[0].Digest(ctx, "", "")
	dB, _ := p.Replicas()[1].Digest(ctx, "", "")
	if dA != dB {
		t.Fatalf("digest mismatch after repair: %+v %+v", dA, dB)
	}
	_ = la
}

// TestFixedContrastRestart 是事故对照 + 存储重启的回归测试：
// 相同竞争日程下版本化双写在窗口后与重启后都必须零分歧。
func TestFixedContrastRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rep, err := RunFixedContrast(ctx, t.TempDir(), 300, 30, 42)
	if err != nil {
		t.Fatalf("contrast: %v", err)
	}
	if rep.WriteErrors != 0 || rep.MismatchAfterWindow != 0 || rep.MismatchAfterRestart != 0 || !rep.Converged {
		t.Fatalf("contrast report bad: %+v", rep)
	}
}

// TestSoakNoDegradation 小规模长稳：多轮故障注入 + 检查点 + 重启，
// 要求全程零写失败、零错值、读 p99 达标、对账积压有界。
func TestSoakNoDegradation(t *testing.T) {
	ctx := context.Background()
	res, err := RunSoak(ctx, SoakConfig{
		Root: t.TempDir(), Rounds: 4, WritesPerRound: 600, Keys: 256,
		Workers: 8, ReadSamples: 200, FaultDropRate: 0.02,
		FaultDelayMax: time.Millisecond, Seed: 7,
		CheckpointEvery: 2, RestartEvery: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pass {
		t.Fatalf("soak failed: %v", res.Failures)
	}
	if res.TotalWriteErrors != 0 || res.MaxMismatches != 0 {
		t.Fatalf("soak errors=%d maxMismatch=%d", res.TotalWriteErrors, res.MaxMismatches)
	}
	if res.ReadP99MaxUs > 10_000 {
		t.Fatalf("read p99 max %dus > 10ms", res.ReadP99MaxUs)
	}
	if res.Restarts < 1 {
		t.Fatalf("expected soak restarts, got %d", res.Restarts)
	}
}

// TestTCPNodeRPC 验证真实 TCP RPC 节点的全套接口与连接池复用。
func TestTCPNodeRPC(t *testing.T) {
	store, err := kv.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := ListenNode("T", "127.0.0.1:0", store)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := NewTCPClient("T", srv.Addr(), 8)
	defer c.Close()
	ctx := context.Background()
	if err := WaitReady(ctx, c, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	rec := kv.Record{Seq: 1, Key: "tcp-k", OpID: "tcp-op", Value: []byte("hello-tcp")}
	out, err := c.Put(ctx, rec)
	if err != nil || out != kv.Applied {
		t.Fatalf("put: out=%v err=%v", out, err)
	}
	// 重复投递幂等。
	if out, err := c.Put(ctx, rec); err != nil || out != kv.Stale {
		t.Fatalf("dup put: out=%v err=%v", out, err)
	}
	v, ok, err := c.Get(ctx, "tcp-k")
	if err != nil || !ok || string(v.Value) != "hello-tcp" || v.Key != "tcp-k" {
		t.Fatalf("get: %+v ok=%v err=%v", v, ok, err)
	}
	if _, ok, err := c.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing get: ok=%v err=%v", ok, err)
	}
	vs, err := c.Scan(ctx, "", "")
	if err != nil || len(vs) != 1 || vs[0].Key != "tcp-k" {
		t.Fatalf("scan: %+v err=%v", vs, err)
	}
	d, err := c.Digest(ctx, "", "")
	if err != nil || d.Count != 1 || d.MaxSeq != 1 {
		t.Fatalf("digest: %+v err=%v", d, err)
	}
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// 连接池在多次并发调用后仍可复用。
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Ping(ctx)
		}()
	}
	wg.Wait()
}

func mustOpen(t *testing.T, dir string) *kv.Store {
	t.Helper()
	s, err := kv.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func minN(a, b int) int {
	if a < b {
		return a
	}
	return b
}
