package mountver

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

// memDev 是确定性的内存块设备。
type memDev struct {
	mu     sync.Mutex
	blocks map[int][]byte
}

func newMemDev() *memDev { return &memDev{blocks: map[int][]byte{}} }

func (d *memDev) Read(bno int) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, ok := d.blocks[bno]
	if !ok {
		return nil, errors.New("块不存在")
	}
	return append([]byte(nil), data...), nil
}

func (d *memDev) put(bno int, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.blocks[bno] = append([]byte(nil), data...)
}

const testBlockSize = 64

func blockOf(s string) []byte {
	b := make([]byte, testBlockSize)
	copy(b, s)
	return b
}

// buildImage 构造指定版本的镜像：超级块在 0、根 inode 在 1，
// v3 的特性块在 2，负载块从 metaBlocks 开始摆放。
func buildImage(t *testing.T, version int, payload [][]byte, mutate func(*Block)) *memDev {
	t.Helper()
	dev := newMemDev()
	total := int(metaBlocks(version)) + len(payload)
	sb := Block{
		Magic:     Magic,
		Version:   version,
		BlockSize: testBlockSize,
		Total:     int64(total),
		Free:      int64(len(payload)),
		Features:  0x1234,
	}
	if mutate != nil {
		mutate(&sb)
	}
	dev.put(0, Encode(sb))
	dev.put(1, blockOf("root-inode"))
	if version == Version3 {
		dev.put(2, blockOf("v3-feature-block"))
	}
	for i, p := range payload {
		dev.put(total-len(payload)+i, p)
	}
	return dev
}

func goodImages(t *testing.T, payload [][]byte) map[int]*memDev {
	return map[int]*memDev{
		Version2: buildImage(t, Version2, payload, nil),
		Version3: buildImage(t, Version3, payload, nil),
	}
}

// 要求 1：两个版本都能挂载，且归一化视图正确。
func TestMountBothVersions(t *testing.T) {
	payload := [][]byte{blockOf("data-0"), blockOf("data-1")}
	m := New(Config{})
	for version, dev := range goodImages(t, payload) {
		h, err := m.Mount(context.Background(), dev)
		if err != nil {
			t.Fatalf("v%d 应能挂载：%v", version, err)
		}
		if h.Superblock().Version != version {
			t.Fatalf("版本回读错误：%d", h.Superblock().Version)
		}
		if string(h.Root()[:len("root-inode")]) != "root-inode" {
			t.Fatalf("v%d 根 inode 不一致", version)
		}
		if err := h.Close(m); err != nil {
			t.Fatalf("关闭失败：%v", err)
		}
	}
	if m.Active() != 0 || m.Total() != 2 {
		t.Fatalf("计数错误：active=%d total=%d", m.Active(), m.Total())
	}
}

// 要求 2：失败原因各自独立、可区分。
func TestDistinguishableErrors(t *testing.T) {
	payload := [][]byte{blockOf("data-0")}

	cases := []struct {
		name string
		dev  func() *memDev
		want error
	}{
		{
			name: "魔数错误",
			dev: func() *memDev {
				d := buildImage(t, Version3, payload, nil)
				raw := d.blocks[0]
				raw[0] = 0 // 魔数先于校验和判定
				return d
			},
			want: ErrBadMagic,
		},
		{
			name: "校验和错误",
			dev: func() *memDev {
				d := buildImage(t, Version3, payload, nil)
				raw := d.blocks[0]
				raw[15] ^= 0xFF // 改 Total 字段但不重算 crc
				return d
			},
			want: ErrChecksum,
		},
		{
			name: "字段越界",
			dev: func() *memDev {
				return buildImage(t, Version2, payload, func(sb *Block) { sb.Free = sb.Total + 1 })
			},
			want: ErrRange,
		},
		{
			name: "版本过旧 v1",
			dev: func() *memDev {
				return buildImage(t, Version2, payload, func(sb *Block) { sb.Version = 1 })
			},
			want: ErrVersionOld,
		},
		{
			name: "版本过新 v4",
			dev: func() *memDev {
				return buildImage(t, Version3, payload, func(sb *Block) { sb.Version = 4 })
			},
			want: ErrVersionNew,
		},
		{
			name: "根 inode 不可读",
			dev: func() *memDev {
				d := buildImage(t, Version2, payload, nil)
				delete(d.blocks, 1)
				return d
			},
			want: ErrIO,
		},
	}

	m := New(Config{})
	seen := map[error]bool{}
	for _, tc := range cases {
		_, err := m.Mount(context.Background(), tc.dev())
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s：期望 %v，实得 %v", tc.name, tc.want, err)
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s：错误应携带现场 *Error", tc.name)
		}
		seen[tc.want] = true
	}
	if len(seen) != len(cases) {
		t.Fatalf("错误类别被合并：%v", seen)
	}

	// 头部截断同样归为越界而不是 panic。
	short := newMemDev()
	short.put(0, make([]byte, 10))
	if _, err := m.Mount(context.Background(), short); !errors.Is(err, ErrRange) {
		t.Fatalf("截断超级块应判 ErrRange：%v", err)
	}
}

// slowDev 的读会阻塞，直到 release 关闭，用来验证挂载预算。
type slowDev struct{ release chan struct{} }

func (s *slowDev) Read(int) ([]byte, error) {
	<-s.release
	return nil, errors.New("迟到的读结果")
}

func waitGoroutines(t *testing.T, baseline int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("goroutine 泄漏：基准 %d 当前 %d", baseline, runtime.NumGoroutine())
}

// 要求 3：挂载有预算，设备卡死时快速失败，默认预算即 3 秒。
func TestMountBudgetAndTimeout(t *testing.T) {
	if DefaultBudget != 3*time.Second {
		t.Fatalf("默认预算应为 3 秒，实得 %v", DefaultBudget)
	}
	baseline := runtime.NumGoroutine()

	m := New(Config{Budget: 80 * time.Millisecond})
	dev := &slowDev{release: make(chan struct{})}
	start := time.Now()
	_, err := m.Mount(context.Background(), dev)
	elapsed := time.Now().Sub(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("卡死设备应超时：%v", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("超时失败不够快：%v", elapsed)
	}
	close(dev.release) // 放行悬挂的读，验证超时路径不泄漏 goroutine
	waitGoroutines(t, baseline)

	// 预算给足时，正常设备一次挂载远低于预算。
	fast := buildImage(t, Version3, [][]byte{blockOf("x")}, nil)
	start = time.Now()
	h, err := New(Config{Budget: 100 * time.Millisecond}).Mount(context.Background(), fast)
	if err != nil || time.Since(start) >= 100*time.Millisecond {
		t.Fatalf("正常设备应在预算内挂载：err=%v 耗时=%v", err, time.Since(start))
	}
	if err := h.Close(nil); err != nil {
		t.Fatal(err)
	}
}

// 要求 4：同一份内容，v2/v3 挂载后读到的字节完全一致。
func TestReadConsistencyAcrossVersions(t *testing.T) {
	payload := [][]byte{blockOf("alpha"), blockOf("beta"), blockOf("gamma")}
	imgs := goodImages(t, payload)
	m := New(Config{})
	handles := map[int]*Handle{}
	for v, dev := range imgs {
		h, err := m.Mount(context.Background(), dev)
		if err != nil {
			t.Fatalf("v%d 挂载失败：%v", v, err)
		}
		handles[v] = h
	}
	for i, want := range payload {
		got2, err := handles[Version2].Read(int64(i))
		if err != nil {
			t.Fatalf("v2 读块 %d：%v", i, err)
		}
		got3, err := handles[Version3].Read(int64(i))
		if err != nil {
			t.Fatalf("v3 读块 %d：%v", i, err)
		}
		if string(got2) != string(want) || string(got3) != string(want) {
			t.Fatalf("块 %d 内容不一致：v2=%q v3=%q want=%q", i, got2, got3, want)
		}
	}
	// 越界读与关闭后读各自有独立错误。
	if _, err := handles[Version2].Read(int64(len(payload))); !errors.Is(err, ErrRange) {
		t.Fatalf("越界读应判 ErrRange：%v", err)
	}
	for _, h := range handles {
		if err := h.Close(m); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Read(0); !errors.Is(err, ErrNotMounted) {
			t.Fatalf("关闭后读应判 ErrNotMounted：%v", err)
		}
		if err := h.Close(m); !errors.Is(err, ErrNotMounted) {
			t.Fatalf("重复关闭应判 ErrNotMounted：%v", err)
		}
	}
	if m.Active() != 0 {
		t.Fatalf("活动挂载未归零：%d", m.Active())
	}
}

// 要求 5：版本边界上长期交替挂载，耗时与计数都不退化。
func TestLongRunVersionBoundary(t *testing.T) {
	const rounds = 300
	m := New(Config{Budget: time.Second})
	var maxElapsed time.Duration
	classified := map[error]int{}

	for i := 0; i < rounds; i++ {
		version := Version2 + i%2 // 每轮都踩一次 v2→v3 边界
		switch i % 10 {
		case 0: // 周期性混入损坏镜像，验证错误始终可区分
			dev := buildImage(t, version, nil, func(sb *Block) { sb.Version = 9 })
			start := time.Now()
			_, err := m.Mount(context.Background(), dev)
			maxElapsed = maxDur(maxElapsed, time.Since(start))
			if !errors.Is(err, ErrVersionNew) {
				t.Fatalf("第 %d 轮：损坏镜像分类错误：%v", i, err)
			}
			classified[ErrVersionNew]++
			continue
		case 1:
			dev := buildImage(t, version, nil, func(sb *Block) { sb.Free = sb.Total + 1 })
			_, err := m.Mount(context.Background(), dev)
			if !errors.Is(err, ErrRange) {
				t.Fatalf("第 %d 轮：%v", i, err)
			}
			classified[ErrRange]++
			continue
		}

		payload := [][]byte{blockOf("p0"), blockOf("p1")}
		dev := buildImage(t, version, payload, nil)
		start := time.Now()
		h, err := m.Mount(context.Background(), dev)
		elapsed := time.Since(start)
		maxElapsed = maxDur(maxElapsed, elapsed)
		if err != nil {
			t.Fatalf("第 %d 轮挂载失败：%v", i, err)
		}
		got, err := h.Read(0)
		if err != nil || string(got) != string(payload[0]) {
			t.Fatalf("第 %d 轮读取不一致：%v %q", i, err, got)
		}
		if err := h.Close(m); err != nil {
			t.Fatal(err)
		}
	}
	if m.Active() != 0 {
		t.Fatalf("长期运行后活动挂载泄漏：%d", m.Active())
	}
	// 有界 I/O：单次挂载只读取固定两块，耗时不随轮次增长。
	if maxElapsed >= 100*time.Millisecond {
		t.Fatalf("出现退化：最大挂载耗时 %v", maxElapsed)
	}
	if m.Total() != rounds-classified[ErrVersionNew]-classified[ErrRange] {
		t.Fatalf("成功计数不符：total=%d", m.Total())
	}
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// 要求 6：并发挂载/读取/关闭；成功读到的内容一致，失败类型可区分。
func TestConcurrentMounts(t *testing.T) {
	payload := [][]byte{blockOf("c0"), blockOf("c1")}
	goodV2 := buildImage(t, Version2, payload, nil)
	goodV3 := buildImage(t, Version3, payload, nil)
	badMagic := buildImage(t, Version2, payload, func(sb *Block) { sb.Magic = 0 })
	badVersion := buildImage(t, Version3, payload, func(sb *Block) { sb.Version = 4 })

	type tc struct {
		name string
		dev  Device
		want error // nil 表示应成功
	}
	cases := []tc{
		{"v2", goodV2, nil},
		{"v3", goodV3, nil},
		{"bad-magic", badMagic, ErrBadMagic},
		{"bad-version", badVersion, ErrVersionNew},
	}

	const goroutines = 32
	const rounds = 20
	m := New(Config{Budget: time.Second})
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[error]int{}

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				for _, c := range cases {
					h, err := m.Mount(context.Background(), c.dev)
					if c.want != nil {
						if !errors.Is(err, c.want) {
							t.Errorf("%s：期望 %v 实得 %v", c.name, c.want, err)
						}
						mu.Lock()
						seen[c.want]++
						mu.Unlock()
						continue
					}
					if err != nil {
						t.Errorf("%s：挂载失败 %v", c.name, err)
						continue
					}
					for i, want := range payload {
						got, rerr := h.Read(int64(i))
						if rerr != nil || string(got) != string(want) {
							t.Errorf("%s：并发读取不一致：%v %q", c.name, rerr, got)
						}
					}
					mu.Lock()
					seen[nil]++
					mu.Unlock()
					if err := h.Close(m); err != nil {
						t.Errorf("关闭失败：%v", err)
					}
				}
			}
		}()
	}
	wg.Wait()

	if m.Active() != 0 {
		t.Fatalf("并发结束后活动挂载泄漏：%d", m.Active())
	}
	for _, c := range cases {
		key := c.want
		if seen[key] == 0 {
			t.Fatalf("并发下未观测到类别 %v", key)
		}
	}
	if seen[nil] != goroutines*rounds*2 {
		t.Fatalf("成功挂载次数不符：%d", seen[nil])
	}
}

// v2 没有特性块，归一化后特性位按零值处理。
func TestEffectiveFeatures(t *testing.T) {
	if EffectiveFeatures(Block{Version: Version2, Features: 0xFFFF}) != 0 {
		t.Fatal("v2 特性位应归一化为 0")
	}
	if EffectiveFeatures(Block{Version: Version3, Features: 7}) != 7 {
		t.Fatal("v3 特性位应保留")
	}
}
