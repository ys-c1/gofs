package xattr

import (
	"testing"

	"gofs/internal/model"
)

func TestSetGetRemove(t *testing.T) {
	s := New()
	if err := s.Set(1, "u.a", []byte("x"), 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(1, "u.b", []byte("y"), 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(1, "u.c", []byte("z"), 2); err != model.ErrNoSpace {
		t.Fatal("超上限应报错")
	}
	if v, err := s.Get(1, "u.a"); err != nil || string(v) != "x" {
		t.Fatalf("读属性不对：%s %v", v, err)
	}
	if err := s.Remove(1, "u.a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(1, "u.a"); err != model.ErrNotFound {
		t.Fatal("删除后应报错")
	}
	if s.Count(1) != 1 {
		t.Fatalf("属性数应为 1：%d", s.Count(1))
	}
}
