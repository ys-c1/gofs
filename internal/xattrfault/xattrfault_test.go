package xattrfault

import "testing"

func TestSilentDrop(t *testing.T) {
	attrs := map[string]string{"a": "1", "b": "2"}
	ok, err := Set(attrs, "c", "3", 2, true)
	if ok || err {
		t.Fatalf("静默丢弃应返回失败且无错误：%v %v", ok, err)
	}
	if _, exists := attrs["c"]; exists {
		t.Fatal("不应写入")
	}
	ok2, err2 := Set(attrs, "c", "3", 2, false)
	if ok2 || !err2 {
		t.Fatalf("严格模式应报错：%v %v", ok2, err2)
	}
	if ok3, _ := Set(attrs, "a", "9", 2, true); !ok3 {
		t.Fatal("覆盖已有键应允许")
	}
}
