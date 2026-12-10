package block

import (
	"errors"
	"sync"
	"testing"

	"gofs/internal/model"
)

func TestReadWriteAndCorrupt(t *testing.T) {
	raw := NewRawMem(4, 8)
	d := NewMirror(raw, 2)
	buf := make([]byte, 8)
	copy(buf, "abc")
	if err := d.Write(0, buf); err != nil {
		t.Fatal(err)
	}
	got, err := d.Read(0)
	if err != nil || string(got[:3]) != "abc" {
		t.Fatalf("读回不对：%v %v", got, err)
	}
	if err := d.Write(0, []byte("short")); err == nil {
		t.Fatal("长度不符应报错")
	}
	// 主副本损坏：读应自动从镜像自愈，且返回正确内容。
	if err := d.Flip(0, 0, 0); err != nil {
		t.Fatal(err)
	}
	got, err = d.Read(0)
	if err != nil || string(got[:3]) != "abc" {
		t.Fatalf("镜像自愈失败：%v %v", got, err)
	}
	// 自愈后主副本 CRC 恢复，直接物理读也应通过。
	if _, err := raw.ReadAt(0); err != nil {
		t.Fatalf("主副本未恢复：%v", err)
	}
	// 两个副本都损坏：必须报错，禁止返回错误内容。
	_ = d.Flip(0, 0, 0)
	_ = d.Flip(0, 1, 0)
	if _, err := d.Read(0); !errors.Is(err, model.ErrCorrupt) {
		t.Fatalf("双副本损坏应报 ErrCorrupt：%v", err)
	}
}

func TestConcurrentRW(t *testing.T) {
	raw := NewRawMem(64, 64)
	d := NewMirror(raw, 32)
	// 先把全部块初始化为合法形态：首字节=块号；写者随后做覆盖写。
	seed := make([]byte, 64)
	for b := 0; b < 32; b++ {
		seed[0] = byte(b)
		if err := d.Write(b, seed); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	// 4 个写者各占 8 个固定块；每个块的写入值首字节固定为块号。
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			buf := make([]byte, 64)
			for i := 0; i < 200; i++ {
				bno := w*8 + i%8
				buf[0] = byte(bno)
				buf[1] = byte(i)
				if err := d.Write(bno, buf); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	// 读者：要么报错，要么读到某次完整写入留下的自洽内容
	// （CRC 已由设备验证；首字节必须等于块号，排除撕裂/串块）。
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				bno := r*8 + i%8
				got, err := d.Read(bno)
				if err != nil {
					t.Error(err)
					return
				}
				if got[0] != byte(bno) {
					t.Errorf("块 %d 读到错误内容：%d", bno, got[0])
					return
				}
			}
		}(r)
	}
	wg.Wait()
}
