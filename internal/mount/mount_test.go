package mount

import (
	"testing"

	"gofs/internal/model"
)

func TestRemountReadOnly(t *testing.T) {
	s := &State{}
	if err := s.Remount(Options{}); err != model.ErrNotFound {
		t.Fatal("未挂载应报错")
	}
	if err := s.Mount(Options{UID: 0}); err != nil {
		t.Fatal(err)
	}
	s.TrackWrite(3)
	if err := s.Remount(Options{ReadOnly: true, UID: 0}); err != model.ErrInUse {
		t.Fatal("有未完成写不应切只读")
	}
	s.DoneWrite(3)
	if err := s.Remount(Options{ReadOnly: true, UID: 0}); err != nil {
		t.Fatal(err)
	}
	if !s.Options().ReadOnly {
		t.Fatal("应为只读")
	}
	if err := s.Mount(Options{}); err != model.ErrBadOption {
		t.Fatal("重复挂载应报错")
	}
}
