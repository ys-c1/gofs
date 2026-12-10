package dual

import (
	"fmt"
	"math/rand"
)

// IncidentConfig 是线上事故（切换后约 0.3% 键读到旧值、重启恢复）的
// 确定性故障模型参数。
type IncidentConfig struct {
	Keys       int     // 键总数（默认 100000）
	ContendP   float64 // 每个键在切换窗口遭遇「并发双写到达翻转 + 易失缓存遮蔽」的概率（0.003）
	Seed       int64   // 主复现随机种子
	SweepSeeds int     // 多种子扫描次数（统计 0.3% 边界的分布）
}

// IncidentResult 是事故复现结果。
type IncidentResult struct {
	Keys                  int       `json:"keys"`
	Seed                  int64     `json:"seed"`
	Contended             int       `json:"contended"`
	MismatchBeforeRestart int       `json:"mismatchBeforeRestart"`
	RateBeforeRestart     float64   `json:"rateBeforeRestart"`
	MismatchAfterRestart  int       `json:"mismatchAfterRestart"`
	RateAfterRestart      float64   `json:"rateAfterRestart"`
	ExactBoundaryMismatch int       `json:"exactBoundaryMismatch"`
	ExactBoundaryRate     float64   `json:"exactBoundaryRate"`
	SweepRates            []float64 `json:"sweepRates"`
	SweepMeanRate         float64   `json:"sweepMeanRate"`
}

// NaiveReadNode 是对事故中「仍在服务读请求的旧/读实例」的机制建模：
//
//	durable  —— 按切换协调者提交序落盘的 WAL 重放状态，始终是正确的最后写；
//	volatile —— 实际服务读的内存表/读缓存。朴素双写没有全局版本序，
//	           同一键的两次并发写在重试/调度下以相反顺序到达，
//	           旧值在易失层最后生效并遮蔽新值；进程重启后易失态丢弃、
//	           从 WAL 重放，读恢复正确 —— 与线上「重启一次才恢复」吻合。
type NaiveReadNode struct {
	durable  map[string]string
	volatile map[string]string
}

func newNaiveReadNode(keys int) *NaiveReadNode {
	return &NaiveReadNode{
		durable:  make(map[string]string, keys),
		volatile: make(map[string]string, keys),
	}
}

// lastValue 是每个键「最后一次写入」的权威值。
func lastValue(k int) string { return fmt.Sprintf("last-value-%06d", k) }

// oldValue 是同一键在窗口内更早的一次写入值。
func oldValue(k int) string { return fmt.Sprintf("old-value-%06d", k) }

// writeCommitted 模拟协调者确认的最后写（WAL/提交序正确）。
func (n *NaiveReadNode) writeCommitted(k int) {
	key := fmt.Sprintf("key-%06d", k)
	n.durable[key] = lastValue(k)
	// 正常情况下易失层同步为新值；事故键由 race 路径改写为旧值。
	n.volatile[key] = lastValue(k)
}

// injectRace 模拟朴素双写的顺序翻转 + 缓存旧值遮蔽：易失读层停在旧值。
func (n *NaiveReadNode) injectRace(k int) {
	key := fmt.Sprintf("key-%06d", k)
	n.volatile[key] = oldValue(k)
}

// Read 走易失读路径（事故现场的读行为）。
func (n *NaiveReadNode) Read(k int) string {
	return n.volatile[fmt.Sprintf("key-%06d", k)]
}

// Restart 模拟强杀/重启：丢弃易失内存与缓存，从持久 WAL（durable）重放。
func (n *NaiveReadNode) Restart() {
	n.volatile = make(map[string]string, len(n.durable))
	for k, v := range n.durable {
		n.volatile[k] = v
	}
}

// countMismatch 统计读值与最后一次写入不一致的键数。
func (n *NaiveReadNode) countMismatch(keys int) int {
	bad := 0
	for k := 0; k < keys; k++ {
		if n.Read(k) != lastValue(k) {
			bad++
		}
	}
	return bad
}

// RunIncidentReplay 运行确定性事故复现：
// 固定种子的伯努利注入 + 精确 0.3% 边界构造 + 多种子扫描 + 重启恢复验证。
func RunIncidentReplay(cfg IncidentConfig) IncidentResult {
	if cfg.Keys <= 0 {
		cfg.Keys = 100000
	}
	if cfg.ContendP <= 0 {
		cfg.ContendP = 0.003
	}
	if cfg.SweepSeeds <= 0 {
		cfg.SweepSeeds = 20
	}
	res := IncidentResult{Keys: cfg.Keys, Seed: cfg.Seed}

	// 1) 主种子随机运行：每个键以 ContendP 概率遭遇事故机制。
	node := newNaiveReadNode(cfg.Keys)
	rng := rand.New(rand.NewSource(cfg.Seed))
	contended := 0
	for k := 0; k < cfg.Keys; k++ {
		node.writeCommitted(k)
		if rng.Float64() < cfg.ContendP {
			node.injectRace(k)
			contended++
		}
	}
	res.Contended = contended
	res.MismatchBeforeRestart = node.countMismatch(cfg.Keys)
	res.RateBeforeRestart = float64(res.MismatchBeforeRestart) / float64(cfg.Keys)

	// 2) 重启恢复：易失态重建后错值归零。
	node.Restart()
	res.MismatchAfterRestart = node.countMismatch(cfg.Keys)
	res.RateAfterRestart = float64(res.MismatchAfterRestart) / float64(cfg.Keys)

	// 3) 精确边界：无放回抽取恰好 round(Keys*0.003) 个键注入，
	//    复现观测到的「约 0.3%」边界点（100000 键 => 300 键 => 0.300%）。
	M := int(float64(cfg.Keys)*cfg.ContendP + 0.5)
	boundary := newNaiveReadNode(cfg.Keys)
	perm := rand.New(rand.NewSource(cfg.Seed ^ 0x5eed)).Perm(cfg.Keys)
	for k := 0; k < cfg.Keys; k++ {
		boundary.writeCommitted(k)
	}
	for i := 0; i < M && i < len(perm); i++ {
		boundary.injectRace(perm[i])
	}
	res.ExactBoundaryMismatch = boundary.countMismatch(cfg.Keys)
	res.ExactBoundaryRate = float64(res.ExactBoundaryMismatch) / float64(cfg.Keys)

	// 4) 多种子扫描：统计事故率围绕 0.3% 的分布（均值应贴近 0.3%）。
	sum := 0.0
	for s := int64(1); s <= int64(cfg.SweepSeeds); s++ {
		n := newNaiveReadNode(cfg.Keys)
		r := rand.New(rand.NewSource(s*1000003 + cfg.Seed))
		bad := 0
		for k := 0; k < cfg.Keys; k++ {
			n.writeCommitted(k)
			if r.Float64() < cfg.ContendP {
				n.injectRace(k)
				bad++
			}
		}
		rate := float64(bad) / float64(cfg.Keys)
		res.SweepRates = append(res.SweepRates, rate)
		sum += rate
	}
	res.SweepMeanRate = sum / float64(cfg.SweepSeeds)
	return res
}
