package kv

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestRecordCodecRoundTrip(t *testing.T) {
	rec := Record{Seq: 42, OpID: "op-1", Key: "k/键-1", Value: []byte("value-\x00\x01\xff"), Tombstone: false}
	b := EncodeRecord(rec)
	got, err := DecodeRecord(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Seq != rec.Seq || got.OpID != rec.OpID || got.Key != rec.Key || !bytes.Equal(got.Value, rec.Value) || got.Tombstone != rec.Tombstone {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", got, rec)
	}

	// 删除记录（空值 + 墓碑）也要往返。
	dl := Record{Seq: 7, Key: "del", Tombstone: true}
	got2, err := DecodeRecord(EncodeRecord(dl))
	if err != nil || !got2.Tombstone || got2.Key != "del" || len(got2.Value) != 0 {
		t.Fatalf("tombstone roundtrip bad: %+v err=%v", got2, err)
	}

	// 损坏输入必须报错而非越界。
	if _, err := DecodeRecord([]byte{99, 0, 1, 2}); err == nil {
		t.Fatal("expected decode error for bad version")
	}
}

func TestWALReplayAndTornTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.log")
	w, err := CreateWAL(path)
	if err != nil {
		t.Fatal(err)
	}
	payloads := [][]byte{[]byte("one"), []byte("two"), []byte("three")}
	for _, p := range payloads {
		if err := w.Append(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// 正常重放。
	w2, err := OpenWAL(path)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]byte
	n, torn, err := w2.ReplayPayloads(func(p []byte) error {
		got = append(got, append([]byte(nil), p...))
		return nil
	})
	if err != nil || torn || n != 3 || len(got) != 3 || string(got[1]) != "two" {
		t.Fatalf("replay n=%d torn=%v err=%v got=%v", n, torn, err, got)
	}
	_ = w2.Close()

	// 追加一个半帧（模拟强杀残留），重放应在半帧处停止并报告 torn，
	// 且已提交的 3 帧完整可读；Reset 后可继续追加。
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0x10, 0x00, 0x00, 0x00, 0xaa, 0xbb}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	w3, _ := OpenWAL(path)
	n, torn, err = w3.ReplayPayloads(func(p []byte) error { return nil })
	if err != nil || !torn || n != 3 {
		t.Fatalf("torn replay n=%d torn=%v err=%v", n, torn, err)
	}
	if err := w3.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := w3.Append([]byte("after-reset")); err != nil {
		t.Fatal(err)
	}
	if err := w3.Close(); err != nil {
		t.Fatal(err)
	}
	w4, _ := OpenWAL(path)
	var keys []string
	_, _, _ = w4.ReplayPayloads(func(p []byte) error {
		keys = append(keys, string(p))
		return nil
	})
	if len(keys) != 1 || keys[0] != "after-reset" {
		t.Fatalf("after reset replay: %v", keys)
	}
	_ = w4.Close()
}

func TestStoreVersionOrderingAndIdempotency(t *testing.T) {
	s, err := Open(t.TempDir(), WithSyncInterval(0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 乱序到达：先高序号后低序号，低序号必须被丢弃。
	if out, err := s.Apply(Record{Seq: 2, Key: "k", OpID: "o2", Value: []byte("v2")}); err != nil || out != Applied {
		t.Fatalf("apply seq2: %v %v", out, err)
	}
	if out, err := s.Apply(Record{Seq: 1, Key: "k", OpID: "o1", Value: []byte("v1")}); err != nil || out != Stale {
		t.Fatalf("apply seq1 should be stale: %v %v", out, err)
	}
	// 同一记录重复投递幂等。
	if out, err := s.Apply(Record{Seq: 2, Key: "k", OpID: "o2", Value: []byte("v2")}); err != nil || out != Stale {
		t.Fatalf("dup should be stale: %v %v", out, err)
	}
	v, ok := s.Get("k")
	if !ok || v.Seq != 2 || string(v.Value) != "v2" || v.Key != "k" {
		t.Fatalf("get after reorder: %+v ok=%v", v, ok)
	}

	// 删除墓碑在更高序号生效。
	if _, err := s.Apply(Record{Seq: 3, Key: "k", Tombstone: true}); err != nil {
		t.Fatal(err)
	}
	v, ok = s.Get("k")
	if !ok || !v.Tombstone || v.Seq != 3 || v.Key != "k" {
		t.Fatalf("tombstone get: %+v ok=%v", v, ok)
	}

	// 参数校验。
	if _, err := s.Apply(Record{Seq: 1, Key: ""}); err == nil {
		t.Fatal("empty key must fail")
	}
	if _, err := s.Apply(Record{Seq: 0, Key: "x"}); err == nil {
		t.Fatal("zero seq must fail")
	}
}

// TestStoreReopenPreservesKeys 是 applyReplay 漏设 Version.Key 的回归测试：
// 重启重放后 Scan/Get 返回的 Version 必须携带正确 Key（这正是双写对账
// 在杀实例重启后产生空键幻影的根因）。
func TestStoreReopenPreservesKeys(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 制造同键多版本与乱序，使 WAL 中存在被淘汰的旧帧。
	recs := []Record{
		{Seq: 1, Key: "key-0001", OpID: "b1", Value: []byte("base")},
		{Seq: 2, Key: "key-0001", OpID: "old1", Value: []byte("old")},
		{Seq: 5, Key: "key-0001", OpID: "new1", Value: []byte("new")},
		{Seq: 3, Key: "key-0002", OpID: "b2", Value: []byte("two")},
		{Seq: 4, Key: "key-0003", OpID: "b3", Value: []byte("three")},
	}
	// 按乱序应用（高序号先到），验证版本规则。
	order := []int{0, 2, 1, 4, 3}
	for _, i := range order {
		if _, err := s.Apply(recs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	vs := s2.Scan("", "")
	if len(vs) != 3 {
		t.Fatalf("scan len=%d want 3", len(vs))
	}
	for _, v := range vs {
		if v.Key == "" {
			t.Fatalf("scanned version has empty key: %+v", v)
		}
	}
	want := map[string]struct {
		seq uint64
		val string
	}{
		"key-0001": {5, "new"},
		"key-0002": {3, "two"},
		"key-0003": {4, "three"},
	}
	for _, v := range vs {
		w := want[v.Key]
		if v.Seq != w.seq || string(v.Value) != w.val {
			t.Fatalf("key=%s got seq=%d val=%q want seq=%d val=%q", v.Key, v.Seq, v.Value, w.seq, w.val)
		}
		if gv, ok := s2.Get(v.Key); !ok || gv.Key != v.Key {
			t.Fatalf("Get key mismatch: %+v ok=%v", gv, ok)
		}
	}

	// 指纹确定性：同一状态两次 Digest 必须相同（排序哈希，不受 map 遍历序影响）。
	c1, sum1, m1 := s2.Digest("", "")
	c2, sum2, m2 := s2.Digest("", "")
	if c1 != 3 || c2 != 3 || sum1 != sum2 || m1 != 5 || m2 != 5 {
		t.Fatalf("digest nondeterministic: %d/%d %x/%x %d/%d", c1, c2, sum1, sum2, m1, m2)
	}
}

func TestStoreCheckpointRotatesWAL(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, WithSyncInterval(0))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := s.Apply(Record{Seq: uint64(i + 1), Key: "cp-key", OpID: "op", Value: bytes.Repeat([]byte("x"), 32)}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := s.Checkpoint()
	if err != nil || before <= 0 {
		t.Fatalf("checkpoint before=%d err=%v", before, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "snap.bin")); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	st := s.Stats()
	if st.WALBytes != 0 || st.Checkpoints != 1 {
		t.Fatalf("after checkpoint stats: %+v", st)
	}
	// 检查点后继续写，再关闭重开：快照 + 新 WAL 都要生效。
	if _, err := s.Apply(Record{Seq: 51, Key: "cp-key", Value: []byte("after-cp")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	v, ok := s2.Get("cp-key")
	if !ok || v.Seq != 51 || string(v.Value) != "after-cp" || v.Key != "cp-key" {
		t.Fatalf("post-checkpoint reopen: %+v ok=%v", v, ok)
	}
}

func TestStoreConcurrent(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const goroutines = 16
	const per = 200
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				key := "conc-key" // 同一键高并发版本竞争
				seq := uint64(g*per + i + 1)
				if _, err := s.Apply(Record{Seq: seq, Key: key, OpID: "c", Value: []byte("v")}); err != nil {
					t.Errorf("apply: %v", err)
					return
				}
				_, _ = s.Get(key)
				_ = s.Scan("", "")
				_, _, _ = s.Digest("", "")
			}
		}(g)
	}
	wg.Wait()
	// 最高序号版本必须可见且 Key 正确。
	v, ok := s.Get("conc-key")
	if !ok || v.Seq != goroutines*per || v.Key != "conc-key" {
		t.Fatalf("final: %+v ok=%v", v, ok)
	}
	// 关闭重开后状态一致。
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	v2, ok := s2.Get("conc-key")
	if !ok || v2.Seq != goroutines*per {
		t.Fatalf("reopen final: %+v ok=%v", v2, ok)
	}
}

func TestStoreGroupSyncInterval(t *testing.T) {
	// 组提交模式下写入立即可读，后台刷盘不影响可见性。
	s, err := Open(t.TempDir(), WithSyncInterval(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Apply(Record{Seq: 1, Key: "k", Value: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.Get("k"); !ok || string(v.Value) != "x" {
		t.Fatalf("read after apply: %+v %v", v, ok)
	}
}
