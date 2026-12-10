package replay

import (
	"testing"
	"time"

	"gofs/internal/model"
)

// fakeDev 是带块大小约束的内存设备，语义对齐 block.Mem。
type fakeDev struct {
	blocks map[int][]byte
	size   int
	fail   map[int]int // block -> 剩余失败次数
}

func newFakeDev(size int) *fakeDev {
	return &fakeDev{blocks: map[int][]byte{}, size: size, fail: map[int]int{}}
}

func (d *fakeDev) Read(block int) ([]byte, error) {
	data, ok := d.blocks[block]
	if !ok {
		return nil, model.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (d *fakeDev) Write(block int, data []byte) error {
	if d.fail[block] > 0 {
		d.fail[block]--
		return model.ErrInUse
	}
	d.blocks[block] = append([]byte(nil), data...)
	return nil
}

func rec(lsn, block int, data string) Record {
	b := []byte(data)
	return Record{LSN: lsn, Block: block, Data: b, CRC: Checksum(b)}
}

// 检查点之后只有 4 条增量记录；检查点之前的记录不应被触碰。
func TestReplayOnlyAfterCheckpoint(t *testing.T) {
	dev := newFakeDev(4)
	recs := []Record{
		rec(1, 10, "old1"),
		rec(2, 11, "old2"),
		rec(3, 20, "new3"),
		rec(4, 21, "new4"),
		rec(5, 22, "new5"),
		rec(6, 23, "new6"),
	}
	// 先把检查点前的旧状态放进设备，模拟上次检查点落盘的一致状态。
	if err := dev.Write(10, []byte("old1")); err != nil {
		t.Fatal(err)
	}
	if err := dev.Write(11, []byte("old2")); err != nil {
		t.Fatal(err)
	}

	res, err := Replay(recs, Checkpoint{LSN: 2}, dev)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 4 || res.Skipped != 2 || res.FromLSN != 3 || res.ToLSN != 6 {
		t.Fatalf("应只回放检查点之后 4 条：%+v", res)
	}
	if res.StopAt != -1 || res.Reason != "" {
		t.Fatalf("完整回放不应有停止原因：%+v", res)
	}
	for _, want := range []struct {
		block int
		data  string
	}{{20, "new3"}, {21, "new4"}, {22, "new5"}, {23, "new6"}} {
		got, err := dev.Read(want.block)
		if err != nil || string(got) != want.data {
			t.Fatalf("块 %d 回放内容不对：%q %v", want.block, got, err)
		}
	}
	// 检查点之前的块保持旧状态。
	got, _ := dev.Read(10)
	if string(got) != "old1" {
		t.Fatalf("检查点前的块不应被重放：%q", got)
	}
}

// 成本只与检查点之后的字节数挂钩：全量 6GB 不应进入成本，12MB 必须满足 6 秒预算。
func TestReplayBudgetScalesWithPostCheckpointBytes(t *testing.T) {
	const (
		fullLogBytes = int64(6 * 1024 * 1024 * 1024)
		postBytes    = int64(12 * 1024 * 1024)
		blockSize    = 4 * 1024
	)
	// 与 90 秒回放 6GB 对得上的设备成本：约 14ns/字节（6GiB × 14ns ≈ 90s），再加 5ms 固定开销。
	cost := Cost{Fixed: 5 * time.Millisecond, NanoPerByte: 14}

	fullEstimate := cost.Estimate(fullLogBytes)
	if fullEstimate < 85*time.Second || fullEstimate > 95*time.Second {
		t.Fatalf("全量估算应对齐 90 秒基线：%v", fullEstimate)
	}
	postEstimate := cost.Estimate(postBytes)
	if postEstimate > 200*time.Millisecond {
		t.Fatalf("12MB 增量估算应远低于预算：%v", postEstimate)
	}
	if cost.Within(fullLogBytes, 6*time.Second) {
		t.Fatal("全量回放必须超预算")
	}
	if !cost.Within(postBytes, 6*time.Second) {
		t.Fatalf("12MB 增量必须满足 6 秒预算，实际估算 %v", postEstimate)
	}

	// ReplayBytes 只数检查点之后、边界之前的字节。
	recs := []Record{
		rec(1, 0, "old"), // 4 字节，检查点之前，不计
		rec(2, 1, "abcd"),
		rec(3, 2, "efgh"),
	}
	if got := ReplayBytes(recs, Checkpoint{LSN: 1}); got != 8 {
		t.Fatalf("待回放字节应为 8：%d", got)
	}
	if got := ReplayBytes(recs, Checkpoint{LSN: 3}); got != 0 {
		t.Fatalf("检查点已覆盖全部记录时应为 0：%d", got)
	}
	if got := ReplayBytes(nil, Checkpoint{}); got != 0 {
		t.Fatalf("空日志字节应为 0：%d", got)
	}
	if got := ReplayBytes(recs, Checkpoint{LSN: -1}); got != 0 {
		t.Fatalf("非法检查点应返回 0：%d", got)
	}

	// 成本的结构性校验：待回放块数 = 12MB / 4KB，与条数口径一致。
	postBlocks := postBytes / blockSize
	if cost.Estimate(postBlocks*blockSize) > 6*time.Second {
		t.Fatal("按块口径也应满足预算")
	}
}

// 断号边界：边界处及边界之后的记录一律不回放，回放范围必须精确。
func TestGapBoundaryStopsReplay(t *testing.T) {
	dev := newFakeDev(4)
	recs := []Record{
		rec(3, 20, "a"),
		rec(4, 21, "b"),
		rec(6, 22, "c"), // 期望 LSN 5，断号
		rec(7, 23, "d"),
	}
	res, err := Replay(recs, Checkpoint{LSN: 2}, dev)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != "gap" || res.StopAt != 2 || res.Applied != 2 || res.ToLSN != 4 {
		t.Fatalf("应在断号处停止，只回放前两条：%+v", res)
	}
	if Gap(recs) != 2 {
		t.Fatalf("Gap 下标应为 2：%d", Gap(recs))
	}
	if _, err := dev.Read(22); err != model.ErrNotFound {
		t.Fatal("断号处记录不得写入")
	}
	if _, err := dev.Read(23); err != model.ErrNotFound {
		t.Fatal("断号之后的记录不得写入")
	}
	// 重号也是断号的一种。
	dup := []Record{rec(3, 20, "a"), rec(3, 21, "b")}
	if Gap(dup) != 1 {
		t.Fatal("重号应判定为断号")
	}
	if Gap([]Record{rec(3, 20, "a")}) != -1 {
		t.Fatal("单条记录不存在断号")
	}
	// ReplayBytes 同样在边界处停止计数。
	if got := ReplayBytes(recs, Checkpoint{LSN: 2}); got != 2 {
		t.Fatalf("断号前只有 2 字节待回放：%d", got)
	}
	// 检查点之后立刻断号：一条都不能回放。
	res2, err := Replay([]Record{rec(9, 1, "x")}, Checkpoint{LSN: 2}, dev)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Applied != 0 || res2.Reason != "gap" || res2.StopAt != 0 || res2.FromLSN != 2 || res2.ToLSN != 2 {
		t.Fatalf("起点断号应零回放：%+v", res2)
	}
}

// 坏 CRC 边界：损坏记录及其后记录都不回放。
func TestCorruptRecordStopsReplay(t *testing.T) {
	dev := newFakeDev(4)
	bad := rec(4, 21, "b")
	bad.Data = []byte("X") // 篡改数据但不更新 CRC
	recs := []Record{
		rec(3, 20, "a"),
		bad,
		rec(5, 22, "c"),
	}
	res, err := Replay(recs, Checkpoint{LSN: 2}, dev)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != "crc" || res.StopAt != 1 || res.Applied != 1 || res.ToLSN != 3 {
		t.Fatalf("应在坏 CRC 处停止：%+v", res)
	}
	if bad.Valid() {
		t.Fatal("篡改后的记录校验应失败")
	}
	if _, err := dev.Read(21); err != model.ErrNotFound {
		t.Fatal("坏记录不得写入")
	}
	if _, err := dev.Read(22); err != model.ErrNotFound {
		t.Fatal("坏记录之后不得继续回放")
	}
	if got := ReplayBytes(recs, Checkpoint{LSN: 2}); got != 1 {
		t.Fatalf("坏记录前只有 1 字节：%d", got)
	}
}

// 回放期间读请求直通设备，写请求被拒绝；挂载激活后写放行。读失败率为 0。
func TestReadsServedDuringReplay(t *testing.T) {
	dev := newFakeDev(4)
	if err := dev.Write(7, []byte("base")); err != nil {
		t.Fatal(err)
	}
	s := &State{}
	if err := s.BeginReplay(); err != nil {
		t.Fatal(err)
	}
	if s.Phase() != PhaseReplaying {
		t.Fatal("应处于回放阶段")
	}
	// 回放期连续读检查点状态块，全部成功。
	for i := 0; i < 100; i++ {
		data, err := s.Read(7, dev)
		if err != nil || string(data) != "base" {
			t.Fatalf("回放期读应直通设备：%q %v", data, err)
		}
	}
	if s.ReadFailureRate() != 0 || s.Reads() != 100 || s.ReadFailed() != 0 {
		t.Fatalf("挂载期读失败率应为 0：%d/%d", s.ReadFailed(), s.Reads())
	}
	// 读一个不存在的块，失败被如实统计：101 次里 1 次，失败率 < 1%。
	if _, err := s.Read(999, dev); err != model.ErrNotFound {
		t.Fatal("不存在的块应返回错误")
	}
	if s.ReadFailureRate() > 0.01 {
		t.Fatalf("读失败率应不超过 1%%：%f", s.ReadFailureRate())
	}
	// 回放期写被拒绝。
	if err := s.Write(8, []byte("w"), dev); err != model.ErrInUse {
		t.Fatalf("回放期写应被拒绝：%v", err)
	}
	if s.WriteDenied() != 1 {
		t.Fatalf("应统计 1 次拒写：%d", s.WriteDenied())
	}
	if err := s.FinishReplay(); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(8, []byte("w"), dev); err != nil {
		t.Fatalf("激活后写应放行：%v", err)
	}
	// 状态机非法流转。
	if err := s.BeginReplay(); err != model.ErrBadOption {
		t.Fatal("激活后不能再次进入回放")
	}
	var fresh State
	if _, err := fresh.Read(0, dev); err != model.ErrBadOption {
		t.Fatal("未进入挂载流程不应接受读")
	}
	if err := fresh.FinishReplay(); err != model.ErrBadOption {
		t.Fatal("未开始回放不能结束")
	}
}

// 回放后逐条校验：一致通过，设备内容被篡改则报错。
func TestVerifyAfterReplay(t *testing.T) {
	dev := newFakeDev(4)
	recs := []Record{rec(3, 20, "abc"), rec(4, 21, "def")}
	res, err := Replay(recs, Checkpoint{LSN: 2}, dev)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(recs, Checkpoint{LSN: 2}, res.ToLSN, dev); err != nil {
		t.Fatalf("回放后校验应通过：%v", err)
	}
	// 只校验 (cp, toLSN] 区间：把 toLSN 收紧到首条，第二条不参与。
	if err := Verify(recs, Checkpoint{LSN: 2}, 3, dev); err != nil {
		t.Fatalf("收紧区间后应通过：%v", err)
	}
	// 篡改设备块，校验必须报 ErrCorrupt。
	dev.blocks[21] = []byte("XXX")
	if err := Verify(recs, Checkpoint{LSN: 2}, 4, dev); err != model.ErrCorrupt {
		t.Fatalf("设备与日志不一致应报损坏：%v", err)
	}
	// 损坏日志记录同样报 ErrCorrupt。
	bad := rec(5, 22, "g")
	bad.CRC = 0
	if err := Verify([]Record{bad}, Checkpoint{LSN: 4}, 5, newFakeDev(4)); err != model.ErrCorrupt {
		t.Fatalf("坏 CRC 应报损坏：%v", err)
	}
}

// 覆盖写天然幂等：崩溃后用同一检查点重放，结果与一次回放一致。
func TestReplayIdempotent(t *testing.T) {
	mkRecs := func() []Record {
		return []Record{
			rec(3, 20, "abc"),
			rec(4, 20, "abd"), // 同一块再次更新，后值胜出
			rec(5, 21, "xy"),
		}
	}
	cp := Checkpoint{LSN: 2}

	dev1 := newFakeDev(4)
	if _, err := Replay(mkRecs(), cp, dev1); err != nil {
		t.Fatal(err)
	}
	dev2 := newFakeDev(4)
	for i := 0; i < 3; i++ { // 模拟崩溃后重复挂载回放
		if _, err := Replay(mkRecs(), cp, dev2); err != nil {
			t.Fatal(err)
		}
	}
	got1, _ := dev1.Read(20)
	got2, _ := dev2.Read(20)
	if string(got1) != "abd" || string(got2) != "abd" {
		t.Fatalf("重复回放应收敛到末值：%q %q", got1, got2)
	}
	other1, _ := dev1.Read(21)
	other2, _ := dev2.Read(21)
	if string(other1) != string(other2) {
		t.Fatalf("幂等重放后设备状态应一致：%q %q", other1, other2)
	}
}

// 设备瞬时写失败：回放停在失败处，错误消除后从检查点重新回放即可收敛。
func TestDeviceErrorAndRetry(t *testing.T) {
	dev := newFakeDev(4)
	dev.fail[21] = 1 // 块 21 第一次写失败
	recs := []Record{rec(3, 20, "a"), rec(4, 21, "b"), rec(5, 22, "c")}
	cp := Checkpoint{LSN: 2}

	res, err := Replay(recs, cp, dev)
	if err != model.ErrInUse || res.Reason != "device" || res.StopAt != 1 || res.Applied != 1 {
		t.Fatalf("设备错误应中断并返回原因：%+v %v", res, err)
	}
	// 重放：从检查点完整再来一遍，最终全部一致。
	res2, err := Replay(recs, cp, dev)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Applied != 3 || res2.ToLSN != 5 {
		t.Fatalf("重试应回放全部 3 条：%+v", res2)
	}
	if err := Verify(recs, cp, res2.ToLSN, dev); err != nil {
		t.Fatalf("重试后校验应通过：%v", err)
	}
}

// Mount 端到端：预算通过则完成回放、校验并激活；超预算直接拒绝。
func TestMountEndToEnd(t *testing.T) {
	dev := newFakeDev(4)
	recs := []Record{
		rec(1, 10, "old"),
		rec(2, 20, "new2"),
		rec(3, 21, "new3"),
	}
	cp := Checkpoint{LSN: 1}
	cost := Cost{Fixed: time.Millisecond, NanoPerByte: 100}

	s, res, err := Mount(recs, cp, dev, cost, 6*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase() != PhaseActive || res.Applied != 2 {
		t.Fatalf("挂载后应激活且只回放增量：phase=%d res=%+v", s.Phase(), res)
	}
	if err := Verify(recs, cp, res.ToLSN, dev); err != nil {
		t.Fatalf("挂载内校验与独立校验都应通过：%v", err)
	}
	// 回放期读直通：挂载完成前的读也已在状态机里验证过，这里确认激活后读写正常。
	if data, err := s.Read(21, dev); err != nil || string(data) != "new3" {
		t.Fatalf("激活后读不对：%q %v", data, err)
	}
	if s.ReadFailureRate() != 0 {
		t.Fatal("读失败率应为 0")
	}

	// 预算过紧：拒绝挂载，且不触碰设备。
	small := newFakeDev(4)
	if _, _, err := Mount(recs, cp, small, cost, time.Microsecond); err != ErrBudget {
		t.Fatalf("超预算应返回 ErrBudget：%v", err)
	}
	if len(small.blocks) != 0 {
		t.Fatal("超预算时不应有任何回放写入")
	}

	// 非法检查点。
	if _, _, err := Mount(recs, Checkpoint{LSN: -1}, dev, cost, 6*time.Second); err != model.ErrBadOption {
		t.Fatalf("非法检查点应报错：%v", err)
	}

	// 断号日志：挂载在边界处停止，但已回放部分校验通过后仍可激活（降级一致）。
	gapped := []Record{rec(2, 20, "a"), rec(4, 21, "c")}
	s2, res2, err := Mount(gapped, Checkpoint{LSN: 1}, dev, cost, 6*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Reason != "gap" || res2.Applied != 1 || s2.Phase() != PhaseActive {
		t.Fatalf("断号应定界后激活：%+v phase=%d", res2, s2.Phase())
	}
}
