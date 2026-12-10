package stream

import (
	"testing"

	"gofs/internal/model"
)

func TestAdmit全程不低于最低速率(t *testing.T) {
	p := Pacer{Low: 100, High: 1000, DevRate: 780, MinRate: 500}
	// 缓存阶段：低水位以下不限速。
	if r, err := p.Admit(0); err != nil || r != -1 {
		t.Fatalf("低水位应不限速：%d %v", r, err)
	}
	// 缓存耗尽后：从低水位扫到高水位再超出，全程不得跌破 500MB/s。
	for dirty := int64(101); dirty <= 2000; dirty++ {
		r, err := p.Admit(dirty)
		if err != nil {
			t.Fatalf("Admit(%d) 出错：%v", dirty, err)
		}
		if r < 500 {
			t.Fatalf("dirty=%d 时速率跌破下限：%d", dirty, r)
		}
	}
	// 设备稳态速率本身低于下限是规划错误，必须报错而不是悄悄跌破。
	bad := Pacer{Low: 100, High: 1000, DevRate: 85, MinRate: 500}
	if _, err := bad.Admit(5000); err != model.ErrBadOption {
		t.Fatalf("设备速率低于下限应报错：%v", err)
	}
}

func TestPrealloc守住碎片度下限(t *testing.T) {
	// 碎片度逼近 1.5 时窗口加倍。
	n, err := Prealloc(1.6, 1.5, 64, 128, 4096)
	if err != nil || n != 256 {
		t.Fatalf("逼近下限应加倍：%d %v", n, err)
	}
	// 碎片度宽裕时窗口回落，保证长期运行不单调膨胀。
	n, err = Prealloc(3.0, 1.5, 64, 256, 4096)
	if err != nil || n != 128 {
		t.Fatalf("宽回应回落：%d %v", n, err)
	}
	// 回落不低于 base，加倍不超过 max。
	if n, _ = Prealloc(3.0, 1.5, 64, 64, 4096); n != 64 {
		t.Fatalf("不应低于 base：%d", n)
	}
	if n, _ = Prealloc(1.0, 1.5, 64, 4096, 4096); n != 4096 {
		t.Fatalf("不应超过 max：%d", n)
	}
	// 长期模拟：碎片度在下限附近震荡，窗口始终在 [base, max] 内。
	cur := 64
	for i := 0; i < 10000; i++ {
		frag := 1.4
		if i%2 == 0 {
			frag = 1.7
		}
		if cur, err = Prealloc(frag, 1.5, 64, cur, 4096); err != nil {
			t.Fatalf("第 %d 轮出错：%v", i, err)
		}
		if cur < 64 || cur > 4096 {
			t.Fatalf("第 %d 轮窗口越界：%d", i, cur)
		}
	}
}

func TestReclaim六十秒内可复用(t *testing.T) {
	r, err := NewReclaimer(60)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Free(100, 50, 1000); err != nil {
		t.Fatal(err)
	}
	// 59 秒时还未到时，不可复用。
	if got := r.Reclaim(1059); len(got) != 0 {
		t.Fatalf("未到期不应复用：%v", got)
	}
	// 第 60 秒必须可复用。
	got := r.Reclaim(1060)
	if len(got) != 1 || got[0].Start != 100 || got[0].Len != 50 {
		t.Fatalf("到期应复用：%v", got)
	}
	if r.Pending() != 0 {
		t.Fatalf("复用后应清空：%d", r.Pending())
	}
}

func TestVisible掉电后无半文件(t *testing.T) {
	recs := []Record{
		{File: "a", Committed: true},
		{File: "b", Committed: false}, // 写到一半掉电
	}
	vis := Visible(recs)
	if !vis["a"] {
		t.Fatal("已提交文件应完整可见")
	}
	if vis["b"] {
		t.Fatal("未提交文件应整体不可见，而不是露出半文件")
	}
}

func TestVerify写后读一致(t *testing.T) {
	data := []byte("sequential-write-block")
	sum := Checksum(data)
	if err := Verify(data, sum); err != nil {
		t.Fatalf("读回一致应通过：%v", err)
	}
	got := append([]byte(nil), data...)
	got[0] ^= 0xff
	if err := Verify(got, sum); err != model.ErrCorrupt {
		t.Fatalf("内容被改应报损坏：%v", err)
	}
}

func TestFairShare并发可复现(t *testing.T) {
	// 同样的写入者数量，多次计算份额必须一致。
	for i := 0; i < 100; i++ {
		s, err := FairShare(4, 2000)
		if err != nil || s != 500 {
			t.Fatalf("份额应恒为 500：%d %v", s, err)
		}
	}
	// 每个写入者都不低于最低速率时，并发吞吐才可复现地达标。
	s, err := FairShare(1, 2000)
	if err != nil || s != 2000 {
		t.Fatalf("单写者应拿满：%d %v", s, err)
	}
	if _, err := FairShare(0, 2000); err != model.ErrBadOption {
		t.Fatalf("无写入者应报参数错：%v", err)
	}
}
