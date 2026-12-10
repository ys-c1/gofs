// Package replay 实现挂载期 WAL 增量回放：
// 只回放检查点之后的记录，在断号或坏记录边界停止，
// 回放期间读请求直通设备，并按字节成本约束回放耗时、回放后逐条校验。
package replay

import (
	"bytes"
	"errors"
	"hash/crc32"
	"time"

	"gofs/internal/model"
)

// ErrBudget 表示回放估算耗时超过挂载预算。
var ErrBudget = errors.New("回放耗时超过预算")

// Record 是一条带校验的 redo 记录，LSN 全局单调递增。
type Record struct {
	LSN   int
	Block int
	Data  []byte
	CRC   uint32
}

// Checksum 返回数据的 CRC32-IEEE 校验值。
func Checksum(data []byte) uint32 { return crc32.ChecksumIEEE(data) }

// Valid 报告记录校验是否匹配（空数据视为非法记录）。
func (r Record) Valid() bool {
	return len(r.Data) > 0 && Checksum(r.Data) == r.CRC
}

// Checkpoint 是已落盘的检查点：LSN <= 该值的记录都已回放到设备。
type Checkpoint struct {
	LSN int
}

// Device 是回放目标设备。
type Device interface {
	Read(block int) ([]byte, error)
	Write(block int, data []byte) error
}

// Gap 返回日志中第一个断号（含重号）的下标；连续或为空时返回 -1。
func Gap(recs []Record) int {
	for i := 1; i < len(recs); i++ {
		if recs[i].LSN != recs[i-1].LSN+1 {
			return i
		}
	}
	return -1
}

// Result 是一次回放的结算。
type Result struct {
	FromLSN int    // 首条实际回放的 LSN；没有回放时等于检查点 LSN
	ToLSN   int    // 末条实际回放的 LSN；没有回放时等于检查点 LSN
	Applied int    // 实际写入设备的条数
	Skipped int    // 检查点之前（含已应用）跳过的条数
	StopAt  int    // 停止处的记录下标；全部处理完为 -1
	Reason  string // 停止原因："" 完整结束，"gap" 断号，"crc" 校验坏，"device" 设备写失败
}

// Replay 只回放检查点之后的记录。
// 遇到断号或坏记录时在边界处停止，边界之后的记录一律不写；
// 按块覆盖写入，同一批记录可安全重复回放（天然幂等）。
func Replay(recs []Record, cp Checkpoint, dev Device) (Result, error) {
	if cp.LSN < 0 {
		return Result{}, model.ErrBadOption
	}
	res := Result{FromLSN: cp.LSN, ToLSN: cp.LSN, StopAt: -1}
	expected := cp.LSN + 1
	for i, r := range recs {
		if r.LSN <= cp.LSN {
			// 检查点之前的记录已落盘，跳过且不参与断号判定。
			res.Skipped++
			continue
		}
		if r.LSN != expected {
			res.StopAt = i
			res.Reason = "gap"
			return res, nil
		}
		if !r.Valid() {
			res.StopAt = i
			res.Reason = "crc"
			return res, nil
		}
		if err := dev.Write(r.Block, r.Data); err != nil {
			res.StopAt = i
			res.Reason = "device"
			return res, err
		}
		if res.Applied == 0 {
			res.FromLSN = r.LSN
		}
		res.ToLSN = r.LSN
		res.Applied++
		expected = r.LSN + 1
	}
	return res, nil
}

// ReplayBytes 统计检查点之后、断号/坏记录边界之前待回放的字节数。
// 定界只看 LSN 与 CRC 元数据，不读取检查点之前的日志内容，
// 因此成本与检查点之后的日志大小（如 12MB）成正比，与全量日志（如 6GB）无关。
func ReplayBytes(recs []Record, cp Checkpoint) int64 {
	if cp.LSN < 0 {
		return 0
	}
	var n int64
	expected := cp.LSN + 1
	for _, r := range recs {
		if r.LSN <= cp.LSN {
			continue
		}
		if r.LSN != expected || !r.Valid() {
			break
		}
		n += int64(len(r.Data))
		expected = r.LSN + 1
	}
	return n
}

// Cost 是回放成本模型：固定开销加按待回放字节计的线性成本。
type Cost struct {
	Fixed       time.Duration
	NanoPerByte int64
}

// Estimate 按待回放字节估算挂载回放耗时。
func (c Cost) Estimate(replayBytes int64) time.Duration {
	return c.Fixed + time.Duration(c.NanoPerByte*replayBytes)
}

// Within 判定估算耗时是否落在预算内。
func (c Cost) Within(replayBytes int64, budget time.Duration) bool {
	return c.Estimate(replayBytes) <= budget
}

// Verify 校验 (cp.LSN, toLSN] 区间内的记录：
// 记录自身 CRC 正确，且设备对应块的内容与记录一致，即"校验对得上"。
func Verify(recs []Record, cp Checkpoint, toLSN int, dev Device) error {
	for _, r := range recs {
		if r.LSN <= cp.LSN || r.LSN > toLSN {
			continue
		}
		if !r.Valid() {
			return model.ErrCorrupt
		}
		got, err := dev.Read(r.Block)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, r.Data) {
			return model.ErrCorrupt
		}
	}
	return nil
}

// Phase 是挂载阶段。
type Phase int

const (
	PhaseInit Phase = iota
	PhaseReplaying
	PhaseActive
)

// State 是挂载状态机。回放期间读请求直通设备（检查点状态本身一致可读），
// 写请求被拒绝，从而把挂载期读失败率压到 0，而不是挂载即 100% 失败。
type State struct {
	phase       Phase
	reads       int
	readFailed  int
	writes      int
	writeDenied int
}

// BeginReplay 进入回放阶段。
func (s *State) BeginReplay() error {
	if s.phase != PhaseInit {
		return model.ErrBadOption
	}
	s.phase = PhaseReplaying
	return nil
}

// FinishReplay 结束回放并激活挂载。
func (s *State) FinishReplay() error {
	if s.phase != PhaseReplaying {
		return model.ErrBadOption
	}
	s.phase = PhaseActive
	return nil
}

// Phase 返回当前挂载阶段。
func (s *State) Phase() Phase { return s.phase }

// Read 处理挂载期读请求：回放阶段也直通设备，不阻断读。
func (s *State) Read(bno int, dev Device) ([]byte, error) {
	if s.phase == PhaseInit {
		return nil, model.ErrBadOption
	}
	s.reads++
	data, err := dev.Read(bno)
	if err != nil {
		s.readFailed++
	}
	return data, err
}

// Write 处理挂载期写请求：回放阶段拒绝，激活后放行。
func (s *State) Write(bno int, data []byte, dev Device) error {
	if s.phase == PhaseInit {
		return model.ErrBadOption
	}
	if s.phase == PhaseReplaying {
		s.writeDenied++
		return model.ErrInUse
	}
	s.writes++
	return dev.Write(bno, data)
}

// Reads 返回累计读请求数。
func (s *State) Reads() int { return s.reads }

// ReadFailed 返回累计读失败数。
func (s *State) ReadFailed() int { return s.readFailed }

// WriteDenied 返回回放期被拒绝的写请求数。
func (s *State) WriteDenied() int { return s.writeDenied }

// ReadFailureRate 返回挂载期读请求失败率；没有读请求时为 0。
func (s *State) ReadFailureRate() float64 {
	if s.reads == 0 {
		return 0
	}
	return float64(s.readFailed) / float64(s.reads)
}

// Mount 执行一次完整挂载：
// 先按成本模型做预算检查（超限直接失败，不扫全量日志），
// 再进入回放态做增量回放，回放后逐条校验，最后激活文件系统。
// 整个回放过程中 State.Read 始终可读设备。
func Mount(recs []Record, cp Checkpoint, dev Device, cost Cost, budget time.Duration) (*State, Result, error) {
	replayBytes := ReplayBytes(recs, cp)
	if !cost.Within(replayBytes, budget) {
		return nil, Result{}, ErrBudget
	}
	s := &State{}
	if err := s.BeginReplay(); err != nil {
		return nil, Result{}, err
	}
	res, err := Replay(recs, cp, dev)
	if err != nil {
		return s, res, err
	}
	if err := Verify(recs, cp, res.ToLSN, dev); err != nil {
		return s, res, err
	}
	if err := s.FinishReplay(); err != nil {
		return s, res, err
	}
	return s, res, nil
}
