package journal

import "testing"

type fakeDev struct{ writes []int }

func (f *fakeDev) Write(b int, _ []byte) error {
	f.writes = append(f.writes, b)
	return nil
}

func TestCommitCheckpoint(t *testing.T) {
	j := &Journal{}
	_ = j.Begin(0, []byte("a"))
	_ = j.Begin(1, []byte("b"))
	if n := j.Commit(); n != 2 {
		t.Fatalf("提交条数不对：%d", n)
	}
	d := &fakeDev{}
	if n, err := j.Checkpoint(d); err != nil || n != 2 {
		t.Fatalf("回放不对：%d %v", n, err)
	}
	if j.Pending() != 0 || len(d.writes) != 2 {
		t.Fatalf("回放后应清空：%d %v", j.Pending(), d.writes)
	}
}
