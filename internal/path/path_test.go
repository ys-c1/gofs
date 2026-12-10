package path

import (
	"testing"

	"gofs/internal/model"
)

func TestNormalize(t *testing.T) {
	got, err := Normalize("/a//b/./c/../d")
	if err != nil || got != "/a/b/d" {
		t.Fatalf("规范化不对：%s %v", got, err)
	}
	if _, err := Normalize("a/b"); err != model.ErrBadOption {
		t.Fatal("相对路径应报错")
	}
	if _, err := Normalize("/../x"); err != model.ErrBadOption {
		t.Fatal("越界 .. 应报错")
	}
}

func TestResolveLoop(t *testing.T) {
	links := map[string]string{"/a": "/b", "/b": "/a"}
	if _, err := Resolve("/a", links, 5); err != model.ErrCorrupt {
		t.Fatalf("成环应报错：%v", err)
	}
	if got, err := Resolve("/a", map[string]string{"/a": "/c"}, 5); err != nil || got != "/c" {
		t.Fatalf("单跳解析不对：%s %v", got, err)
	}
}
